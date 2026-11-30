package appsource

import (
	"encoding/json"
	"strings"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appitempaging"
)

func outlineRemoteRead(turns []appwire.Turn, incarnation, older string) appwire.ThreadReadResponse {
	return appwire.ThreadReadResponse{
		Thread:      appwire.Thread{ID: "thread", Evener: appwire.EvenerThread{Ref: "local:thread"}, Turns: turns},
		Snapshot:    &appwire.SnapshotIdentity{Incarnation: incarnation},
		OlderCursor: older,
	}
}

func decodeRemoteParams[T any](params json.RawMessage) (T, error) {
	var decoded T
	err := json.Unmarshal(params, &decoded)
	return decoded, err
}

func TestRemoteHubOutlineFeatureGate(t *testing.T) {
	source, calls := newScriptedRemoteWithFeatures(t, "host", appwire.FeatureSet{}, func(method string, _ json.RawMessage) scriptedReply {
		switch method {
		case appwire.MethodThreadRead:
			return scriptedReply{result: outlineRemoteRead(outlinePositions(1, 3), "inc-1", "")}
		case appwire.MethodThreadTurnsList:
			return scriptedReply{result: appwire.ThreadTurnsListResponse{Data: outlinePositions(1, 3), Snapshot: &appwire.SnapshotIdentity{Incarnation: "inc-1"}}}
		case appwire.MethodThreadHistoryItemsFetch:
			return scriptedReply{result: appwire.ThreadHistoryItemsFetchResponse{}}
		}
		return scriptedReply{}
	})
	outline := appwire.ThreadReadParams{Ref: "host:thread", ItemsView: appwire.ItemsViewOutline, IncludeTurns: true}
	if _, err := source.ReadThread(t.Context(), outline); !appwire.IsOutlineUnsupported(err) {
		t.Fatalf("legacy outline read = %v, want outline unsupported", err)
	}
	if recorded := wireCalls(calls()); len(recorded) != 0 {
		t.Fatalf("refused outline read reached the remote: %+v", recorded)
	}

	full := outline
	full.ItemsView = string(appwire.TurnItemsViewFull)
	full.ItemLimit = 200
	if _, err := source.ReadThread(t.Context(), full); err != nil {
		t.Fatalf("legacy full read: %v", err)
	}
	recorded := wireCalls(calls())
	if len(recorded) != 1 {
		t.Fatalf("legacy full read calls = %d, want 1", len(recorded))
	}
	forwarded, err := decodeRemoteParams[appwire.ThreadReadParams](recorded[0].params)
	if err != nil {
		t.Fatalf("decode forwarded read: %v", err)
	}
	if forwarded.ItemLimit != appwire.TranscriptItemPageLimit {
		t.Fatalf("legacy read forwarded limit = %d, want %d", forwarded.ItemLimit, appwire.TranscriptItemPageLimit)
	}

	if _, err := source.ListTurns(t.Context(), appwire.ThreadTurnsListParams{Ref: "host:thread", ItemsView: appwire.ItemsViewOutline}); !appwire.IsOutlineUnsupported(err) {
		t.Fatalf("legacy outline list = %v, want outline unsupported", err)
	}
	if recorded := wireCalls(calls()); len(recorded) != 1 {
		t.Fatalf("refused outline list reached the remote: %+v", recorded)
	}

	if _, err := source.FetchHistoryItems(t.Context(), appwire.ThreadHistoryItemsFetchParams{Ref: "host:thread", Incarnation: "inc-1", Positions: []appwire.ThreadItemPosition{{Entry: 1}}}); !appwire.IsOutlineUnsupported(err) {
		t.Fatalf("legacy history items fetch = %v, want outline unsupported", err)
	}
	if recorded := wireCalls(calls()); len(recorded) != 1 {
		t.Fatalf("refused history items fetch reached the remote: %+v", recorded)
	}
}

func TestRemoteHubOutlineStatelessContinuation(t *testing.T) {
	pageIncarnation := "inc-1"
	var pageCall appwire.ThreadTurnsListParams
	source, _ := newScriptedRemoteWithFeatures(t, "host", appwire.FeatureSet{HistoryOutlineV1: true}, func(method string, params json.RawMessage) scriptedReply {
		if method != appwire.MethodThreadTurnsList {
			t.Errorf("unexpected %s", method)
			return scriptedReply{}
		}
		decoded, err := decodeRemoteParams[appwire.ThreadTurnsListParams](params)
		if err != nil {
			t.Errorf("decode turns list params: %v", err)
			return scriptedReply{}
		}
		pageCall = decoded
		return scriptedReply{result: appwire.ThreadTurnsListResponse{
			Data:     outlinePositions(1, 500),
			Snapshot: &appwire.SnapshotIdentity{Incarnation: pageIncarnation},
		}}
	})
	read := appwire.ThreadReadParams{Ref: "host:thread", ItemsView: appwire.ItemsViewOutline, IncludeTurns: true}
	result, err := source.ItemCandidatesFromRead(t.Context(), read, outlineRemoteRead(outlinePositions(1, 1500), "inc-1", "native-older"))
	if err != nil {
		t.Fatalf("ItemCandidatesFromRead: %v", err)
	}
	if len(result.Candidates.Candidates) != 1000 || result.Exhausted {
		t.Fatalf("remote outline read page = %d candidates, exhausted=%v; want 1000,false", len(result.Candidates.Candidates), result.Exhausted)
	}
	if result.Candidates.OlderCursor == "" {
		t.Fatal("remote outline read minted no continuation")
	}
	if count := retainedPagingStateCount(t, &source.itemPaging); count != 0 {
		t.Fatalf("remote outline read retained %d paging states", count)
	}

	list := appwire.ThreadTurnsListParams{Ref: "host:thread", ItemsView: appwire.ItemsViewOutline, Cursor: result.Candidates.OlderCursor}
	next, err := source.ListItemCandidates(t.Context(), list)
	if err != nil {
		t.Fatalf("cursor ListItemCandidates: %v", err)
	}
	if pageCall.ThreadID != "" {
		t.Fatalf("forwarded thread id = %q, want the caller's empty id preserved", pageCall.ThreadID)
	}
	if pageCall.Cursor != "" || pageCall.Before == nil || pageCall.Before.Entry != 501 || pageCall.ItemsView != appwire.ItemsViewOutline {
		t.Fatalf("forwarded page params = %+v, want decoded outline boundary", pageCall)
	}
	if len(next.Candidates.Candidates) != 500 || !next.Exhausted {
		t.Fatalf("remote outline page = %d candidates, exhausted=%v; want 500,true", len(next.Candidates.Candidates), next.Exhausted)
	}
	if count := retainedPagingStateCount(t, &source.itemPaging); count != 0 {
		t.Fatalf("remote outline continuation retained %d paging states", count)
	}

	pageIncarnation = "inc-2"
	if _, err := source.ListItemCandidates(t.Context(), list); !isTranscriptItemCursorStale(err) {
		t.Fatalf("stale remote outline continuation = %v, want stale cursor", err)
	}

	pageIncarnation = "inc-1"
	before, err := source.ListItemCandidates(t.Context(), appwire.ThreadTurnsListParams{
		Ref: "host:thread", ItemsView: appwire.ItemsViewOutline, Before: &appwire.ThreadItemPosition{Entry: 501},
	})
	if err != nil {
		t.Fatalf("cursorless ListItemCandidates: %v", err)
	}
	if len(before.Candidates.Candidates) != 500 || !before.Exhausted {
		t.Fatalf("cursorless remote outline page = %d candidates, exhausted=%v; want 500,true", len(before.Candidates.Candidates), before.Exhausted)
	}
}

func TestRemoteHubSavedFallbackOutlineReadContinuesInFullView(t *testing.T) {
	native, err := appitempaging.EncodeCursor(appitempaging.CursorIdentity{
		ThreadRef:         "native",
		Incarnation:       "inc-1",
		ProjectionVersion: 1,
	}, appwire.ThreadItemPosition{Entry: 41})
	if err != nil {
		t.Fatal(err)
	}
	var pageCall appwire.ThreadTurnsListParams
	source, _ := newScriptedRemoteWithFeatures(t, "host", appwire.FeatureSet{HistoryOutlineV1: true}, func(method string, params json.RawMessage) scriptedReply {
		if method != appwire.MethodThreadTurnsList {
			t.Errorf("unexpected %s", method)
			return scriptedReply{}
		}
		decoded, err := decodeRemoteParams[appwire.ThreadTurnsListParams](params)
		if err != nil {
			t.Errorf("decode turns list params: %v", err)
			return scriptedReply{}
		}
		pageCall = decoded
		return scriptedReply{result: appwire.ThreadTurnsListResponse{
			Data:     outlinePositions(1, 40),
			Snapshot: &appwire.SnapshotIdentity{Incarnation: "inc-1"},
		}}
	})
	read := appwire.ThreadReadParams{Ref: "host:thread", ItemsView: appwire.ItemsViewOutline, IncludeTurns: true}
	response := outlineRemoteRead(outlinePositions(41, 80), "inc-1", native)
	response.ServingFacts = &appwire.HistoryServingFacts{ServedFrom: "saved-index", FallbackReason: "live-read-empty"}
	result, err := source.ItemCandidatesFromRead(t.Context(), read, response)
	if err != nil {
		t.Fatalf("ItemCandidatesFromRead: %v", err)
	}
	if len(result.Candidates.Candidates) != 40 || result.Exhausted {
		t.Fatalf("saved fallback read page = %d candidates, exhausted=%v; want 40,false", len(result.Candidates.Candidates), result.Exhausted)
	}
	if result.Candidates.OlderCursor == "" {
		t.Fatal("saved fallback read minted no continuation")
	}
	if count := retainedPagingStateCount(t, &source.itemPaging); count != 1 {
		t.Fatalf("saved fallback read retained %d paging states, want 1", count)
	}

	next, err := source.ListItemCandidates(t.Context(), appwire.ThreadTurnsListParams{
		Ref: "host:thread", ItemsView: string(appwire.TurnItemsViewFull), Cursor: result.Candidates.OlderCursor,
	})
	if err != nil {
		t.Fatalf("saved fallback full-view continuation: %v", err)
	}
	if pageCall.ItemsView != string(appwire.TurnItemsViewFull) || pageCall.Cursor != native {
		t.Fatalf("forwarded continuation = %+v, want full view at the remote cursor", pageCall)
	}
	if len(next.Candidates.Candidates) != 40 || !next.Exhausted {
		t.Fatalf("saved fallback older page = %d candidates, exhausted=%v; want 40,true", len(next.Candidates.Candidates), next.Exhausted)
	}
}

func TestRemoteHubReadItemCandidatesPreservesThreadIDAndServingFacts(t *testing.T) {
	source, _ := newScriptedRemoteWithFeatures(t, "host", appwire.FeatureSet{HistoryOutlineV1: true}, func(method string, params json.RawMessage) scriptedReply {
		if method != appwire.MethodThreadHistoryRead {
			t.Errorf("unexpected %s", method)
			return scriptedReply{}
		}
		forwarded, err := decodeRemoteParams[appwire.ThreadReadParams](params)
		if err != nil {
			t.Errorf("decode read params: %v", err)
			return scriptedReply{}
		}
		if forwarded.ThreadID != "" {
			t.Errorf("forwarded thread id = %q, want empty", forwarded.ThreadID)
		}
		return scriptedReply{result: appwire.ThreadHistoryReadResponse{
			ThreadReadResponse: outlineRemoteRead(outlinePositions(1, 3), "inc-1", ""),
			HistoryServingFacts: appwire.HistoryServingFacts{
				ServedFrom: "live-daemon",
				InstanceID: "instance-1",
			},
		}}
	})
	result, err := source.ReadItemCandidates(appwire.WithHistoryServingFacts(t.Context()), appwire.ThreadReadParams{
		Ref: "host:thread", ItemsView: appwire.ItemsViewOutline,
	})
	if err != nil {
		t.Fatalf("ReadItemCandidates: %v", err)
	}
	if result.History.ServingFacts == nil || result.History.ServingFacts.ServedFrom != "live-daemon" {
		t.Fatalf("serving facts = %+v, want live-daemon", result.History.ServingFacts)
	}
	if result.Identity.Incarnation != "inc-1" {
		t.Fatalf("identity incarnation = %q, want inc-1", result.Identity.Incarnation)
	}
}

func TestRemoteHubLegacyHistoryReadDowngrades(t *testing.T) {
	source, calls := newScriptedRemoteWithFeatures(t, "host", appwire.FeatureSet{}, func(method string, _ json.RawMessage) scriptedReply {
		switch method {
		case appwire.MethodThreadHistoryRead:
			return scriptedReply{wireErr: &appwire.WireError{Code: appwire.CodeMethodNotFound, Message: "unknown method"}}
		case appwire.MethodThreadRead:
			return scriptedReply{result: outlineRemoteRead(outlinePositions(1, 2), "inc-1", "")}
		}
		t.Errorf("unexpected %s", method)
		return scriptedReply{}
	})
	out, err := source.ReadThread(appwire.WithHistoryServingFacts(t.Context()), appwire.ThreadReadParams{
		Ref: "host:thread", IncludeTurns: true, ItemsView: string(appwire.TurnItemsViewFull),
	})
	if err != nil {
		t.Fatalf("legacy downgraded read: %v", err)
	}
	if out.ServingFacts == nil || out.ServingFacts.ServingFactsUnavailableReason != "older-source" {
		t.Fatalf("legacy serving facts = %+v, want older-source", out.ServingFacts)
	}
	recorded := wireCalls(calls())
	if len(recorded) != 2 || recorded[0].method != appwire.MethodThreadHistoryRead || recorded[1].method != appwire.MethodThreadRead {
		t.Fatalf("legacy downgrade calls = %+v, want history then legacy read", recorded)
	}
}

// outlineTranslationItem builds an untranslated wire item carrying remote-local
// refs. Each response needs its own copy: translating a response rewrites the
// delegate pointer and image slices in place, so a shared item would arrive at
// the wire already translated and pass a translation assertion it never earned.
func outlineTranslationItem() appwire.ThreadItem {
	return appwire.ThreadItem{
		ID:            "outline-item",
		Type:          "agentMessage",
		TranscriptKey: "outline-key",
		Position:      &appwire.ThreadItemPosition{Entry: 1},
		OutlineMeta: &appwire.ThreadItemOutlineMeta{
			Delegate: &appwire.OutlineDelegateMeta{DelegateID: "d1", TranscriptRef: "local:child"},
		},
		Images:       []appwire.InputItem{{Type: "image", URL: "/doc/image?session=child&path=a.png"}},
		OutputImages: []appwire.OutputImage{{Source: "tool", URL: "/s/child/images/" + strings.Repeat("a", 64)}},
	}
}

func TestRemoteHubOutlineTranslation(t *testing.T) {
	source, _ := newScriptedRemoteWithFeatures(t, "host", appwire.FeatureSet{HistoryOutlineV1: true}, func(method string, _ json.RawMessage) scriptedReply {
		if method != appwire.MethodThreadHistoryItemsFetch {
			t.Errorf("unexpected %s", method)
			return scriptedReply{}
		}
		return scriptedReply{result: appwire.ThreadHistoryItemsFetchResponse{
			Items:    []appwire.ThreadItem{outlineTranslationItem()},
			Snapshot: &appwire.SnapshotIdentity{Incarnation: "inc-1"},
		}}
	})

	translated := source.TranslateItem(outlineTranslationItem())
	if translated.OutlineMeta == nil || translated.OutlineMeta.Delegate == nil || translated.OutlineMeta.Delegate.TranscriptRef != "host:child" {
		t.Fatalf("translated outline delegate = %+v, want host:child", translated.OutlineMeta)
	}
	if len(translated.Images) != 1 || !strings.Contains(translated.Images[0].URL, "host%3Achild") {
		t.Fatalf("translated input image = %+v, want a host-qualified doc route", translated.Images)
	}
	if len(translated.OutputImages) != 1 || !strings.Contains(translated.OutputImages[0].URL, "host:child") {
		t.Fatalf("translated output image = %+v, want a host-qualified sha route", translated.OutputImages)
	}

	fetched, err := source.FetchHistoryItems(t.Context(), appwire.ThreadHistoryItemsFetchParams{
		Ref: "host:thread", Incarnation: "inc-1", Positions: []appwire.ThreadItemPosition{{Entry: 1}},
	})
	if err != nil {
		t.Fatalf("FetchHistoryItems: %v", err)
	}
	if len(fetched.Items) != 1 || fetched.Items[0].OutlineMeta == nil || fetched.Items[0].OutlineMeta.Delegate == nil || fetched.Items[0].OutlineMeta.Delegate.TranscriptRef != "host:child" {
		t.Fatalf("fetched outline item = %+v, want translated delegate ref", fetched.Items)
	}
	if !strings.Contains(fetched.Items[0].Images[0].URL, "host%3Achild") {
		t.Fatalf("fetched outline image = %+v, want translated route", fetched.Items)
	}

	changesSource, _ := newScriptedRemoteWithFeatures(t, "host", appwire.FeatureSet{}, func(method string, _ json.RawMessage) scriptedReply {
		if method != appwire.MethodThreadRead {
			t.Errorf("unexpected %s", method)
			return scriptedReply{}
		}
		return scriptedReply{result: appwire.ThreadReadResponse{
			Thread:   appwire.Thread{ID: "thread", Evener: appwire.EvenerThread{Ref: "local:thread"}},
			Snapshot: &appwire.SnapshotIdentity{Incarnation: "inc-1"},
			Changes: &appwire.HistoryChanges{
				Items: []appwire.ThreadItem{outlineTranslationItem()},
				Turns: []appwire.Turn{{ID: "t", Items: []appwire.ThreadItem{outlineTranslationItem()}}},
			},
			DeltaOnly: true,
		}}
	})
	read, err := changesSource.ReadThread(t.Context(), appwire.ThreadReadParams{Ref: "host:thread", IncludeTurns: true, ItemsView: string(appwire.TurnItemsViewFull)})
	if err != nil {
		t.Fatalf("changes read: %v", err)
	}
	if read.Changes == nil || len(read.Changes.Items) != 1 || read.Changes.Items[0].OutlineMeta == nil || read.Changes.Items[0].OutlineMeta.Delegate == nil || read.Changes.Items[0].OutlineMeta.Delegate.TranscriptRef != "host:child" {
		t.Fatalf("translated changes item = %+v, want translated delegate ref", read.Changes)
	}
	if !strings.Contains(read.Changes.Items[0].Images[0].URL, "host%3Achild") {
		t.Fatalf("translated changes image = %+v, want translated route", read.Changes.Items[0].Images)
	}
	if read.Changes.Turns[0].Items[0].OutlineMeta == nil || read.Changes.Turns[0].Items[0].OutlineMeta.Delegate == nil || read.Changes.Turns[0].Items[0].OutlineMeta.Delegate.TranscriptRef != "host:child" {
		t.Fatalf("translated changes turn item = %+v, want translated delegate ref", read.Changes.Turns[0].Items[0])
	}
	if !strings.Contains(read.Changes.Turns[0].Items[0].Images[0].URL, "host%3Achild") {
		t.Fatalf("translated changes turn image = %+v, want translated route", read.Changes.Turns[0].Items[0].Images)
	}
}
