package appsource

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/appwire"
)

type outlineRemoteFixture struct {
	features appwire.FeatureSet
	dispatch func(*appwire.Request) (any, error)
	mu       sync.Mutex
	calls    []appwire.Request
}

func (f *outlineRemoteFixture) recordedCalls() []appwire.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]appwire.Request(nil), f.calls...)
}

func newOutlineRemoteSource(t *testing.T, fixture *outlineRemoteFixture) *RemoteHubSource {
	t.Helper()
	transport := newScriptedReplyTransport(true, func(request *appwire.Request) (any, error) {
		if request.Method == appwire.MethodInitialize {
			return appwire.InitializeResponse{ProtocolVersion: appwire.ProtocolVersion, Features: fixture.features}, nil
		}
		fixture.mu.Lock()
		fixture.calls = append(fixture.calls, *request)
		fixture.mu.Unlock()
		return fixture.dispatch(request)
	})
	client := appwire.NewClient(transport)
	client.Start(t.Context())
	if _, err := client.Initialize(t.Context(), appwire.InitializeParams{}); err != nil {
		t.Fatalf("initialize remote fixture: %v", err)
	}
	source := NewRemoteHubSource("host", nil, func(context.Context, string) (*appwire.Client, error) {
		return client, nil
	})
	t.Cleanup(func() { _ = client.Close() })
	return source
}

func outlineRemoteRead(turns []appwire.Turn, incarnation, older string) appwire.ThreadReadResponse {
	return appwire.ThreadReadResponse{
		Thread:      appwire.Thread{ID: "thread", Evener: appwire.EvenerThread{Ref: "local:thread"}, Turns: turns},
		Snapshot:    &appwire.SnapshotIdentity{Incarnation: incarnation},
		OlderCursor: older,
	}
}

func decodeRemoteParams[T any](request appwire.Request) (T, error) {
	var params T
	err := json.Unmarshal(request.Params, &params)
	return params, err
}

func TestRemoteHubOutlineFeatureGate(t *testing.T) {
	fixture := &outlineRemoteFixture{
		dispatch: func(request *appwire.Request) (any, error) {
			switch request.Method {
			case appwire.MethodThreadRead:
				return outlineRemoteRead(outlinePositions(1, 3), "inc-1", ""), nil
			case appwire.MethodThreadTurnsList:
				return appwire.ThreadTurnsListResponse{Data: outlinePositions(1, 3), Snapshot: &appwire.SnapshotIdentity{Incarnation: "inc-1"}}, nil
			case appwire.MethodThreadHistoryItemsFetch:
				return appwire.ThreadHistoryItemsFetchResponse{}, nil
			}
			return nil, nil
		},
	}
	source := newOutlineRemoteSource(t, fixture)
	outline := appwire.ThreadReadParams{Ref: "host:thread", ItemsView: appwire.ItemsViewOutline, IncludeTurns: true}
	if _, err := source.ReadThread(t.Context(), outline); !appwire.IsOutlineUnsupported(err) {
		t.Fatalf("legacy outline read = %v, want outline unsupported", err)
	}
	if calls := fixture.recordedCalls(); len(calls) != 0 {
		t.Fatalf("refused outline read reached the remote: %+v", calls)
	}

	full := outline
	full.ItemsView = string(appwire.TurnItemsViewFull)
	full.ItemLimit = 200
	if _, err := source.ReadThread(t.Context(), full); err != nil {
		t.Fatalf("legacy full read: %v", err)
	}
	calls := fixture.recordedCalls()
	if len(calls) != 1 {
		t.Fatalf("legacy full read calls = %d, want 1", len(calls))
	}
	forwarded, err := decodeRemoteParams[appwire.ThreadReadParams](calls[0])
	if err != nil {
		t.Fatalf("decode forwarded read: %v", err)
	}
	if forwarded.ItemLimit != appwire.TranscriptItemPageLimit {
		t.Fatalf("legacy read forwarded limit = %d, want %d", forwarded.ItemLimit, appwire.TranscriptItemPageLimit)
	}

	fixture.mu.Lock()
	fixture.calls = nil
	fixture.mu.Unlock()
	if _, err := source.ListTurns(t.Context(), appwire.ThreadTurnsListParams{Ref: "host:thread", ItemsView: appwire.ItemsViewOutline}); !appwire.IsOutlineUnsupported(err) {
		t.Fatalf("legacy outline list = %v, want outline unsupported", err)
	}
	if calls := fixture.recordedCalls(); len(calls) != 0 {
		t.Fatalf("refused outline list reached the remote: %+v", calls)
	}

	if _, err := source.FetchHistoryItems(t.Context(), appwire.ThreadHistoryItemsFetchParams{Ref: "host:thread", Incarnation: "inc-1", Positions: []appwire.ThreadItemPosition{{Entry: 1}}}); !appwire.IsOutlineUnsupported(err) {
		t.Fatalf("legacy history items fetch = %v, want outline unsupported", err)
	}
	if calls := fixture.recordedCalls(); len(calls) != 0 {
		t.Fatalf("refused history items fetch reached the remote: %+v", calls)
	}
}

func TestRemoteHubOutlineStatelessContinuation(t *testing.T) {
	pageIncarnation := "inc-1"
	var pageCall appwire.ThreadTurnsListParams
	fixture := &outlineRemoteFixture{
		features: appwire.FeatureSet{HistoryOutlineV1: true},
		dispatch: func(request *appwire.Request) (any, error) {
			if request.Method != appwire.MethodThreadTurnsList {
				return nil, fmt.Errorf("unexpected %s", request.Method)
			}
			params, err := decodeRemoteParams[appwire.ThreadTurnsListParams](*request)
			if err != nil {
				return nil, err
			}
			pageCall = params
			return appwire.ThreadTurnsListResponse{
				Data:     outlinePositions(1, 500),
				Snapshot: &appwire.SnapshotIdentity{Incarnation: pageIncarnation},
			}, nil
		},
	}
	source := newOutlineRemoteSource(t, fixture)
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

func TestRemoteHubReadItemCandidatesPreservesThreadIDAndServingFacts(t *testing.T) {
	fixture := &outlineRemoteFixture{
		features: appwire.FeatureSet{HistoryOutlineV1: true},
		dispatch: func(request *appwire.Request) (any, error) {
			if request.Method != appwire.MethodThreadHistoryRead {
				return nil, fmt.Errorf("unexpected %s", request.Method)
			}
			params, err := decodeRemoteParams[appwire.ThreadReadParams](*request)
			if err != nil {
				return nil, err
			}
			if params.ThreadID != "" {
				return nil, fmt.Errorf("forwarded thread id = %q, want empty", params.ThreadID)
			}
			return appwire.ThreadHistoryReadResponse{
				ThreadReadResponse:  outlineRemoteRead(outlinePositions(1, 3), "inc-1", ""),
				HistoryServingFacts: appwire.HistoryServingFacts{ServedFrom: "live-daemon", InstanceID: "instance-1"},
			}, nil
		},
	}
	source := newOutlineRemoteSource(t, fixture)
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
	fixture := &outlineRemoteFixture{
		dispatch: func(request *appwire.Request) (any, error) {
			switch request.Method {
			case appwire.MethodThreadHistoryRead:
				return nil, appwire.WireError{Code: appwire.CodeMethodNotFound, Message: "unknown method"}
			case appwire.MethodThreadRead:
				return outlineRemoteRead(outlinePositions(1, 2), "inc-1", ""), nil
			}
			return nil, fmt.Errorf("unexpected %s", request.Method)
		},
	}
	source := newOutlineRemoteSource(t, fixture)
	out, err := source.ReadThread(appwire.WithHistoryServingFacts(t.Context()), appwire.ThreadReadParams{
		Ref: "host:thread", IncludeTurns: true, ItemsView: string(appwire.TurnItemsViewFull),
	})
	if err != nil {
		t.Fatalf("legacy downgraded read: %v", err)
	}
	if out.ServingFacts == nil || out.ServingFacts.ServingFactsUnavailableReason != "older-source" {
		t.Fatalf("legacy serving facts = %+v, want older-source", out.ServingFacts)
	}
	calls := fixture.recordedCalls()
	if len(calls) != 2 || calls[0].Method != appwire.MethodThreadHistoryRead || calls[1].Method != appwire.MethodThreadRead {
		t.Fatalf("legacy downgrade calls = %+v, want history then legacy read", calls)
	}
}

func TestRemoteHubOutlineTranslation(t *testing.T) {
	item := appwire.ThreadItem{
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
	fixture := &outlineRemoteFixture{
		features: appwire.FeatureSet{HistoryOutlineV1: true},
		dispatch: func(request *appwire.Request) (any, error) {
			if request.Method != appwire.MethodThreadHistoryItemsFetch {
				return nil, fmt.Errorf("unexpected %s", request.Method)
			}
			return appwire.ThreadHistoryItemsFetchResponse{
				Items:    []appwire.ThreadItem{item},
				Snapshot: &appwire.SnapshotIdentity{Incarnation: "inc-1"},
			}, nil
		},
	}
	source := newOutlineRemoteSource(t, fixture)

	translated := source.TranslateItem(item)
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
		t.Fatalf("fetched outline image = %+v, want translated route", fetched.Items[0].Images)
	}

	changesFixture := &outlineRemoteFixture{
		dispatch: func(request *appwire.Request) (any, error) {
			if request.Method != appwire.MethodThreadRead {
				return nil, fmt.Errorf("unexpected %s", request.Method)
			}
			return appwire.ThreadReadResponse{
				Thread:    appwire.Thread{ID: "thread", Evener: appwire.EvenerThread{Ref: "local:thread"}},
				Snapshot:  &appwire.SnapshotIdentity{Incarnation: "inc-1"},
				Changes:   &appwire.HistoryChanges{Items: []appwire.ThreadItem{item}, Turns: []appwire.Turn{{ID: "t", Items: []appwire.ThreadItem{item}}}},
				DeltaOnly: true,
			}, nil
		},
	}
	changesSource := newOutlineRemoteSource(t, changesFixture)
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
