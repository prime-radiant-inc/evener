package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appitempaging"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
	daemonserver "primeradiant.com/evener/server"
)

func TestHubRPCItemListNativeSuccessLegacyIdentityError(t *testing.T) {
	const ref = "remote:item-list-parity"
	identity := appitempaging.CursorIdentity{
		ThreadRef:         ref,
		Incarnation:       "item-list-parity",
		ProjectionVersion: 1,
	}
	candidates := testItemCandidates(45)
	for i := range candidates {
		candidates[i].HasEarlierItems = i > 0
		candidates[i].HasLaterItems = i+1 < len(candidates)
	}
	turns, err := appitempaging.RegroupTurnFragments(candidates)
	if err != nil {
		t.Fatalf("group fixture: %v", err)
	}
	for i := range turns {
		// The legacy page contains the complete turn. The conversion helper
		// derives per-item boundaries from the item indexes, so the turn-level
		// flags must not repeat the candidate-run flags used by the native case.
		turns[i].HasEarlierItems = false
		turns[i].HasLaterItems = false
	}
	olderCursor, err := appitempaging.EncodeCursor(identity, candidates[0].Position)
	if err != nil {
		t.Fatalf("encode fixture cursor: %v", err)
	}
	thread := appwire.Thread{
		ID:        "item-list-parity",
		SessionID: "item-list-parity",
		CWD:       "/tmp/item-list-parity",
		Evener:    appwire.EvenerThread{Ref: ref},
	}
	read := appwire.ThreadReadResponse{Thread: thread}
	list := appwire.ThreadTurnsListResponse{
		Data:       turns,
		NextCursor: olderCursor,
	}
	nativeResult := appsource.ItemCandidateResult{
		Candidates: appitempaging.TranscriptItemWindow{Candidates: candidates, OlderCursor: olderCursor},
		Identity:   identity,
		Exhausted:  false,
	}

	for _, tc := range []struct {
		name      string
		canceled  bool
		wantError bool
	}{
		{name: "packed page"},
		{name: "canceled source", canceled: true, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			if tc.canceled {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}

			native := &remoteItemPackingRPCSource{itemPackingRPCSource{
				read:                 read,
				readCandidates:       nativeResult,
				rejectLegacyItemList: true,
				listCandidates: func(ctx context.Context, _ appwire.ThreadTurnsListParams) (appsource.ItemCandidateResult, error) {
					if tc.canceled {
						return appsource.ItemCandidateResult{}, ctx.Err()
					}
					return nativeResult, nil
				},
			}}
			legacy := &legacyItemListRPCSource{
				read: read,
				list: list,
			}

			nativeResponse, nativeErr := dispatchHubItemList(ctx, t, native, ref)
			_, legacyErr := dispatchHubItemList(ctx, t, legacy, ref)
			if tc.wantError {
				if !errors.Is(nativeErr, context.Canceled) || !errors.Is(legacyErr, context.Canceled) {
					t.Fatalf("canceled errors = native %v, legacy %v; want context.Canceled", nativeErr, legacyErr)
				}
				return
			}
			if nativeErr != nil {
				t.Fatalf("native list error = %v", nativeErr)
			}
			if !errors.Is(legacyErr, errLegacyItemSourceUnpageable) {
				t.Fatalf("legacy list error = %v, want identity error", legacyErr)
			}
			if got := len(flattenTestItems(nativeResponse.Data)); got != 40 {
				t.Fatalf("packed item count = %d, want 40", got)
			}
			if nativeResponse.NextCursor == "" {
				t.Fatal("packed response omitted older cursor")
			}
		})
	}
}

type remoteItemPackingRPCSource struct{ itemPackingRPCSource }

func (*remoteItemPackingRPCSource) ID() string { return "remote" }

func dispatchHubItemList(ctx context.Context, t *testing.T, source appsource.Source, ref string) (appwire.ThreadTurnsListResponse, error) {
	t.Helper()
	cursor := "opaque-item-cursor"
	if native, ok := source.(*remoteItemPackingRPCSource); ok {
		var err error
		cursor, err = appitempaging.EncodeCursor(native.readCandidates.Identity, native.readCandidates.Candidates.Candidates[40].Position)
		if err != nil {
			t.Fatal(err)
		}
	}
	sources := appsource.NewRegistry()
	sources.Add(source)
	server := newHubAppServer(hubcore.WebConfig{}, sources)
	value, err := server.Router().Dispatch(ctx, appwire.Request{
		ID:     appwire.NewIntID(1),
		Method: appwire.MethodThreadTurnsList,
		Params: mustPagingJSON(t, appwire.ThreadTurnsListParams{Ref: ref, Cursor: cursor, ItemLimit: 40}),
	})
	if err != nil {
		return appwire.ThreadTurnsListResponse{}, err
	}
	response, ok := value.(appwire.ThreadTurnsListResponse)
	if !ok {
		t.Fatalf("item list response = %T, want ThreadTurnsListResponse", value)
	}
	return response, nil
}

type legacyItemListRPCSource struct {
	relayLifecycleSource
	id        string
	read      appwire.ThreadReadResponse
	list      appwire.ThreadTurnsListResponse
	listCalls int
}

func (s *legacyItemListRPCSource) ID() string {
	if s.id != "" {
		return s.id
	}
	return "remote"
}

func (s *legacyItemListRPCSource) ReadThread(ctx context.Context, _ appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	if err := ctx.Err(); err != nil {
		return appwire.ThreadReadResponse{}, err
	}
	return s.read, nil
}

func (*legacyItemListRPCSource) RelayOnThreadRead() bool { return false }

func (s *legacyItemListRPCSource) ListTurns(ctx context.Context, _ appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
	if err := ctx.Err(); err != nil {
		return appwire.ThreadTurnsListResponse{}, err
	}
	s.listCalls++
	return s.list, nil
}

// TestAppRPCAtomicItemPagingEndToEnd keeps the public hub boundary honest for
// every source family. The source fixture is deliberately positioned data,
// rather than a response fixture: the hub must select pages, regroup turn
// fragments, and mint the opaque continuation itself.
func TestAppRPCAtomicItemPagingEndToEnd(t *testing.T) {
	for _, sourceKind := range []string{"live-daemon", "ended-local"} {
		t.Run(sourceKind, func(t *testing.T) {
			ref := pagingSourceID(sourceKind) + ":paging-thread"
			fixture := newRPCAtomicPagingFixture(t, sourceKind, ref)
			if _, ok := fixture.Source.(*appsource.LocalDaemonSource); !ok {
				t.Fatalf("source = %T, want production LocalDaemonSource", fixture.Source)
			}
			sources := appsource.NewRegistry()
			sources.Add(fixture)
			server := newHubAppServer(hubcore.WebConfig{}, sources)

			readValue, err := server.Router().Dispatch(t.Context(), appwire.Request{
				ID: appwire.NewIntID(1), Method: appwire.MethodThreadRead,
				Params: mustPagingJSON(t, appwire.ThreadReadParams{
					Ref: ref, IncludeTurns: true, ItemLimit: 40,
				}),
			})
			if err != nil {
				t.Fatalf("initial thread/read: %v", err)
			}
			read, ok := readValue.(appwire.ThreadReadResponse)
			if !ok {
				t.Fatalf("initial response = %T, want ThreadReadResponse", readValue)
			}
			if got := len(flattenTestItems(read.Thread.Turns)); got != 40 {
				t.Fatalf("initial item count = %d, want 40", got)
			}
			if read.OlderCursor == "" || isDecimalPagingCursor(read.OlderCursor) {
				t.Fatalf("initial cursor = %q, want opaque non-decimal cursor", read.OlderCursor)
			}
			initialCalls := pagingPathCounts(fixture.sourcePathCalls())
			if got := initialCalls[sourceKind+".list"]; got != 0 {
				t.Fatalf("initial %s materialization list calls = %d, want 0; native sequence=%v", sourceKind, got, fixture.sourcePathCalls())
			}
			assertPublicItemPage(t, read.Thread.Turns)
			assertItemPageFitsSoftLimit(t, read)
			all := append([]appwire.ThreadItem(nil), flattenTestItems(read.Thread.Turns)...)
			initialIDs := itemIDs(all)
			allTurns := append([]appwire.Turn(nil), read.Thread.Turns...)
			cursor := read.OlderCursor
			pageCount := 1
			for cursor != "" {
				value, listErr := server.Router().Dispatch(t.Context(), appwire.Request{
					ID: appwire.NewIntID(int64(pageCount + 1)), Method: appwire.MethodThreadTurnsList,
					Params: mustPagingJSON(t, appwire.ThreadTurnsListParams{
						Ref: ref, ItemLimit: 40, Cursor: cursor,
					}),
				})
				if listErr != nil {
					t.Fatalf("older page %d: %v", pageCount, listErr)
				}
				page, ok := value.(appwire.ThreadTurnsListResponse)
				if !ok {
					t.Fatalf("older page %d = %T, want ThreadTurnsListResponse", pageCount, value)
				}
				items := flattenTestItems(page.Data)
				if len(items) == 0 || len(items) > 40 {
					t.Fatalf("older page %d item count = %d, want 1..40", pageCount, len(items))
				}
				assertPublicItemPage(t, page.Data)
				assertItemPageFitsSoftLimit(t, page)
				if page.NextCursor != "" && isDecimalPagingCursor(page.NextCursor) {
					t.Fatalf("older page %d cursor = %q, want opaque non-decimal cursor", pageCount, page.NextCursor)
				}
				all = append(all, items...)
				allTurns = append(allTurns, page.Data...)
				if pageCount == 1 {
					if got := itemIDs(items); !slices.Equal(got, fixture.expectedIDs[:5]) {
						t.Fatalf("older page IDs = %v, want independently defined older page IDs", got)
					}
					if page.NextCursor != "" {
						t.Fatalf("final older page cursor = %q, want exhausted", page.NextCursor)
					}
				}
				cursor = page.NextCursor
				pageCount++
			}
			if pageCount != 2 {
				t.Fatalf("page count = %d, want initial plus one older page", pageCount)
			}

			expected := fixture.expectedIDs
			assertConcreteSourcePaths(t, sourceKind, fixture.sourcePathCalls())
			if !slices.Equal(initialIDs, expected[5:]) {
				t.Fatalf("initial page owns IDs %v, want independently defined newest IDs %v", initialIDs, expected[5:])
			}
			sort.SliceStable(all, func(i, j int) bool {
				if all[i].Position == nil || all[j].Position == nil {
					return i < j
				}
				return all[i].Position.Entry < all[j].Position.Entry ||
					(all[i].Position.Entry == all[j].Position.Entry && all[i].Position.Item < all[j].Position.Item)
			})
			if got := itemIDs(all); !slices.Equal(got, expected) {
				t.Fatalf("flattened IDs = %v, independently projected IDs = %v", got, expected)
			}
			if len(uniquePagingStrings(itemIDs(all))) != len(expected) {
				t.Fatalf("flattened pages duplicate item IDs: %v", itemIDs(all))
			}
			if !containsItem(all, "item_tool_call") || !containsItem(all, "item_tool_result_tool") {
				t.Fatal("tool call/result did not survive the page boundary")
			}
			call := itemByID(all, "item_tool_call")
			result := itemByID(all, "item_tool_result_tool")
			if call.ArgumentsJSON == "" || strings.Trim(result.Output, `"`) != "paging complete" || call.CallID != result.CallID {
				t.Fatalf("split tool call/result = call=%+v result=%+v (args=%q output=%q callID=%q resultCallID=%q source=%q), want complete shared call", call, result, call.ArgumentsJSON, result.Output, call.CallID, result.CallID, sourceKind)
			}
			if !containsTurnItem(read.Thread.Turns, "turn_shared", "item-44") ||
				!containsTurnItem(allTurns, "turn_shared", "item_tool_call") {
				t.Fatal("shared turn did not cross the initial page boundary")
			}
			if !hasCrossBoundaryEntry(fixture.candidates, read.Thread.Turns, all) {
				t.Fatal("shared transcript entry did not cross the page boundary")
			}
			if !fixture.hasConcreteBoundary() {
				t.Fatal("fixture does not place an item, entry, and turn across the page boundary")
			}

			staleCursor := read.OlderCursor
			fixture.replaceIncarnation()
			_, staleErr := server.Router().Dispatch(t.Context(), appwire.Request{
				ID: appwire.NewIntID(99), Method: appwire.MethodThreadTurnsList,
				Params: mustPagingJSON(t, appwire.ThreadTurnsListParams{
					Ref: ref, ItemLimit: 40, Cursor: staleCursor,
				}),
			})
			var wireErr appwire.WireError
			if !errors.As(staleErr, &wireErr) || wireErr.Data == nil {
				t.Fatalf("replaced-incarnation error = %T %v, want typed stale cursor", staleErr, staleErr)
			}
			data, ok := wireErr.Data.(appwire.ErrorData)
			if !ok || data.EvenerErrorInfo != "transcriptItemCursorStale" {
				t.Fatalf("replaced-incarnation wire data = %#v, want transcriptItemCursorStale", wireErr.Data)
			}
			serialized, marshalErr := json.Marshal(appserver.WireError(staleErr))
			if marshalErr != nil {
				t.Fatalf("marshal stale cursor WireError: %v", marshalErr)
			}
			if strings.Contains(string(serialized), staleCursor) {
				t.Fatalf("serialized stale cursor WireError echoes opaque cursor bytes: %s", serialized)
			}
		})
	}
}

func TestHubRPCRealLocalItemReadUsesOneReadAndPreservesHandoff(t *testing.T) {
	const sessionID = "02wMz5Txv733WHFsVy66SR"
	var readCalls atomic.Int32
	var listCalls atomic.Int32
	daemon := appserver.NewServer(appserver.ServerConfig{ServerName: "daemon", SourceID: "local"})
	appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(ctx context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		readCalls.Add(1)
		appserver.SubscribeWithAdmission(ctx, sessionID, false)
		position := appwire.ThreadItemPosition{Entry: 1}
		return appwire.ThreadReadResponse{Thread: appwire.Thread{
			ID: sessionID, SessionID: sessionID, Source: "local", Evener: appwire.EvenerThread{Ref: params.Ref},
			Turns: []appwire.Turn{{ID: "turn_snapshot", Items: []appwire.ThreadItem{{
				ID: "item_snapshot", TurnID: "turn_snapshot", TranscriptKey: "snapshot-key", Position: &position, Text: "snapshot",
			}}}},
		}}, nil
	})
	appserver.HandleTyped(daemon.Router(), appwire.MethodThreadTurnsList, func(context.Context, appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
		listCalls.Add(1)
		return appwire.ThreadTurnsListResponse{}, nil
	})
	daemonHTTP := httptest.NewServer(http.HandlerFunc(daemon.ServeWebSocket))
	t.Cleanup(daemonHTTP.Close)

	runDir := t.TempDir()
	writeRendezvous(t, runDir, rendezvous.Entry{
		PID: 21 * 1000, Protocol: appwire.ProtocolVersion, Endpoint: "ws" + daemonHTTP.URL[len("http"):],
		SourceID: "local", ThreadID: sessionID, SessionID: sessionID,
	})
	roster := hubcore.NewRoster(runDir, nil)
	roster.Refresh()
	hub := newHubRPCTestServer(t, testWebConfig(t, hubcore.WebConfig{RunDir: runDir, Roster: roster}))
	t.Cleanup(hub.Close)
	client := dialHubRPCInitialized(t, hub)
	response, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{
		Ref: "local:" + sessionID, IncludeTurns: true, Subscribe: true, ItemLimit: 40,
	})
	if err != nil {
		t.Fatalf("item thread/read: %v", err)
	}
	if got := itemIDs(flattenTestItems(response.Thread.Turns)); !slices.Equal(got, []string{"item_snapshot"}) {
		t.Fatalf("snapshot item IDs = %v, want [item_snapshot]", got)
	}
	if got := readCalls.Load(); got != 1 {
		t.Fatalf("production Local item read calls = %d, want exactly 1", got)
	}
	if got := listCalls.Load(); got != 0 {
		t.Fatalf("production Local turns/list calls = %d, want 0", got)
	}

	daemon.Broadcast(sessionID, appwire.NotifyHistoryUpdated, appwire.HistoryUpdatedParams{
		ThreadID: sessionID, Ref: "local:" + sessionID,
		Items: []appwire.ThreadItem{{ID: "item_after_snapshot", TurnID: "turn_live", Status: appwire.TurnStatusCompleted}},
	})
	deadline := time.After(2 * time.Second)
	for {
		select {
		case notification := <-client.Notifications():
			if notification.Method != appwire.NotifyHistoryUpdated {
				continue
			}
			var params appwire.HistoryUpdatedParams
			if err := json.Unmarshal(notification.Params, &params); err != nil {
				t.Fatalf("unmarshal relayed item: %v", err)
			}
			if len(params.Items) != 1 || params.Items[0].ID != "item_after_snapshot" {
				t.Fatalf("relayed items = %+v, want item_after_snapshot", params.Items)
			}
			return
		case <-deadline:
			t.Fatal("timed out waiting for post-snapshot notification; handoff was not committed")
		}
	}
}

func TestHubRPCRealLocalBoundedItemReadContinuesNativeCursor(t *testing.T) {
	const sessionID = "bounded-native-cursor"
	const ref = "local:" + sessionID
	daemon := daemonserver.NewServer(daemonserver.ServerConfig{HubToken: "paging-token"})
	var inputs []string
	for i := range 45 {
		inputs = append(inputs, fmt.Sprintf("item-%02d", i))
	}
	serveDaemonTranscript(t, daemon, sessionID, filepath.Join(t.TempDir(), sessionID+".transcript.jsonl"), inputs)
	daemonHTTP := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	t.Cleanup(daemonHTTP.Close)

	runDir := t.TempDir()
	writeRendezvous(t, runDir, rendezvous.Entry{
		Protocol: appwire.ProtocolVersion, Endpoint: "ws" + daemonHTTP.URL[len("http"):], SourceID: "local",
		ThreadID: sessionID, SessionID: sessionID, WorkspaceRef: ref, InstanceID: "instance-1", HubToken: "paging-token",
	})
	roster := hubcore.NewRoster(runDir, nil)
	roster.Refresh()
	hub := newHubRPCTestServer(t, testWebConfig(t, hubcore.WebConfig{RunDir: runDir, Roster: roster}))
	t.Cleanup(hub.Close)
	client := dialHubRPCInitialized(t, hub)

	initial, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{
		Ref: ref, IncludeTurns: true, Subscribe: true, ItemLimit: 40,
	})
	if err != nil {
		t.Fatalf("bounded initial item read: %v", err)
	}
	if got := len(flattenTestItems(initial.Thread.Turns)); got != 40 {
		t.Fatalf("bounded initial item count = %d, want 40", got)
	}
	if initial.OlderCursor == "" {
		t.Fatal("bounded initial item read omitted hub cursor")
	}

	older, err := client.ThreadTurnsList(t.Context(), appwire.ThreadTurnsListParams{
		Ref: ref, ItemLimit: 40, Cursor: initial.OlderCursor,
	})
	if err != nil {
		t.Fatalf("first continuation from bounded initial item read: %v", err)
	}
	items := flattenTestItems(older.Data)
	texts := make([]string, 0, len(items))
	for _, item := range items {
		texts = append(texts, item.Text)
	}
	if !slices.Equal(texts, []string{"item-00", "item-01", "item-02", "item-03", "item-04"}) {
		t.Fatalf("first continuation item text = %v, want exact older items 00..04", texts)
	}
	if older.NextCursor != "" {
		t.Fatalf("first continuation cursor = %q, want exhausted", older.NextCursor)
	}
}

func TestHubRPCRealLocalFreshReadRecoversHiddenNativeReset(t *testing.T) {
	const sessionID = "hidden-native-reset"
	const ref = "local:" + sessionID
	daemon := daemonserver.NewServer(daemonserver.ServerConfig{HubToken: "paging-token"})
	transcriptPath := filepath.Join(t.TempDir(), sessionID+".transcript.jsonl")
	recordGeneration := func(prefix string) {
		var texts []string
		for i := range 45 {
			text := fmt.Sprintf("shared-suffix-%02d", i)
			if i < 5 {
				text = fmt.Sprintf("%s-%02d", prefix, i)
			}
			texts = append(texts, text)
		}
		serveDaemonTranscript(t, daemon, sessionID, transcriptPath, texts)
	}
	recordGeneration("generation-one")
	daemonHTTP := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	t.Cleanup(daemonHTTP.Close)
	runDir := t.TempDir()
	writeRendezvous(t, runDir, rendezvous.Entry{
		Protocol: appwire.ProtocolVersion, Endpoint: "ws" + daemonHTTP.URL[len("http"):], SourceID: "local",
		ThreadID: sessionID, SessionID: sessionID, WorkspaceRef: ref, InstanceID: "instance-1", HubToken: "paging-token",
	})
	roster := hubcore.NewRoster(runDir, nil)
	roster.Refresh()
	hub := newHubRPCTestServer(t, testWebConfig(t, hubcore.WebConfig{RunDir: runDir, Roster: roster}))
	t.Cleanup(hub.Close)
	client := dialHubRPCInitialized(t, hub)
	read := func(replace bool) appwire.ThreadReadResponse {
		response, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{
			Ref: ref, IncludeTurns: true, Subscribe: true, ReplaceSubscription: replace, ItemLimit: 40,
		})
		if err != nil {
			t.Fatalf("bounded read replace=%v: %v", replace, err)
		}
		items := flattenTestItems(response.Thread.Turns)
		if len(items) != 40 || response.OlderCursor == "" {
			t.Fatalf("bounded read replace=%v item count/cursor = %d/%q, want 40/nonempty", replace, len(items), response.OlderCursor)
		}
		return response
	}
	first := read(false)

	// Resetting the real daemon rotates its native cursor identity, while the
	// newest 40 visible items remain byte-identical to the first generation.
	recordGeneration("generation-two")
	fresh := read(true)

	_, err := client.ThreadTurnsList(t.Context(), appwire.ThreadTurnsListParams{
		Ref: ref, ItemLimit: 40, Cursor: first.OlderCursor,
	})
	assertHubStaleCursor(t, "pre-reset cursor", err)

	older, err := client.ThreadTurnsList(t.Context(), appwire.ThreadTurnsListParams{
		Ref: ref, ItemLimit: 40, Cursor: fresh.OlderCursor,
	})
	if err != nil {
		t.Fatalf("fresh replacement cursor unexpectedly stale; want generation-two prefix: %v", err)
	}
	items := flattenTestItems(older.Data)
	if len(items) != 5 {
		t.Fatalf("fresh continuation item count = %d, want 5", len(items))
	}
	for i, item := range items {
		want := fmt.Sprintf("generation-two-%02d", i)
		if item.Text != want {
			t.Fatalf("fresh continuation item %d = %q, want %q", i, item.Text, want)
		}
	}
}

func TestHubRPCRealLocalBoundedItemReadRebasesByteFitBoundary(t *testing.T) {
	const sessionID = "bounded-byte-fit-cursor"
	const ref = "local:" + sessionID
	daemon := daemonserver.NewServer(daemonserver.ServerConfig{HubToken: "paging-token"})
	var texts []string
	for i := range 45 {
		texts = append(texts, fmt.Sprintf("item-%02d-%s", i, strings.Repeat("x", 30000)))
	}
	serveDaemonTranscript(t, daemon, sessionID, filepath.Join(t.TempDir(), sessionID+".transcript.jsonl"), texts)
	daemonHTTP := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	t.Cleanup(daemonHTTP.Close)
	runDir := t.TempDir()
	writeRendezvous(t, runDir, rendezvous.Entry{
		Protocol: appwire.ProtocolVersion, Endpoint: "ws" + daemonHTTP.URL[len("http"):], SourceID: "local",
		ThreadID: sessionID, SessionID: sessionID, WorkspaceRef: ref, InstanceID: "instance-1", HubToken: "paging-token",
	})
	roster := hubcore.NewRoster(runDir, nil)
	roster.Refresh()
	hub := newHubRPCTestServer(t, testWebConfig(t, hubcore.WebConfig{RunDir: runDir, Roster: roster}))
	t.Cleanup(hub.Close)
	client := dialHubRPCInitialized(t, hub)
	initial, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{
		Ref: ref, IncludeTurns: true, Subscribe: true, ItemLimit: 40,
	})
	if err != nil {
		t.Fatalf("byte-fit initial item read: %v", err)
	}
	initialItems := flattenTestItems(initial.Thread.Turns)
	if len(initialItems) == 0 || len(initialItems) >= 40 {
		t.Fatalf("byte-fit initial item count = %d, want nonempty count below 40", len(initialItems))
	}
	if initial.OlderCursor == "" {
		t.Fatal("byte-fit initial item read omitted hub cursor")
	}
	older, err := client.ThreadTurnsList(t.Context(), appwire.ThreadTurnsListParams{
		Ref: ref, ItemLimit: 40, Cursor: initial.OlderCursor,
	})
	if err != nil {
		t.Fatalf("byte-fit continuation: %v", err)
	}
	olderItems := flattenTestItems(older.Data)
	if len(olderItems) <= 5 {
		t.Fatalf("byte-fit continuation item count = %d, want more than retained native five-item prefix", len(olderItems))
	}
	all := append(append([]appwire.ThreadItem(nil), olderItems...), initialItems...)
	sort.SliceStable(all, func(i, j int) bool { return all[i].Text < all[j].Text })
	for i, item := range all {
		prefix := fmt.Sprintf("item-%02d-", i)
		if !strings.HasPrefix(item.Text, prefix) {
			t.Fatalf("byte-fit item %d text prefix = %q, want %q", i, item.Text[:min(len(item.Text), 12)], prefix)
		}
	}
	if len(all) != 45 || older.NextCursor != "" {
		t.Fatalf("byte-fit combined count/cursor = %d/%q, want 45/exhausted", len(all), older.NextCursor)
	}
}

func TestHubRPCRealLocalExhaustedNativePageSplitsByteFit(t *testing.T) {
	const sessionID = "bounded-exhausted-native-page"
	const itemCount = 70
	const itemBytes = 30000
	const ref = "local:" + sessionID
	daemon := daemonserver.NewServer(daemonserver.ServerConfig{HubToken: "paging-token"})
	var texts []string
	for i := range itemCount {
		texts = append(texts, fmt.Sprintf("item-%02d-%s", i, strings.Repeat("x", itemBytes)))
	}
	serveDaemonTranscript(t, daemon, sessionID, filepath.Join(t.TempDir(), sessionID+".transcript.jsonl"), texts)
	daemonHTTP := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	t.Cleanup(daemonHTTP.Close)
	runDir := t.TempDir()
	writeRendezvous(t, runDir, rendezvous.Entry{
		Protocol: appwire.ProtocolVersion, Endpoint: "ws" + daemonHTTP.URL[len("http"):], SourceID: "local",
		ThreadID: sessionID, SessionID: sessionID, WorkspaceRef: ref, InstanceID: "instance-1", HubToken: "paging-token",
	})
	roster := hubcore.NewRoster(runDir, nil)
	roster.Refresh()
	hub := newHubRPCTestServer(t, testWebConfig(t, hubcore.WebConfig{RunDir: runDir, Roster: roster}))
	t.Cleanup(hub.Close)
	client := dialHubRPCInitialized(t, hub)
	initial, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{
		Ref: ref, IncludeTurns: true, Subscribe: true, ItemLimit: 40,
	})
	if err != nil {
		t.Fatalf("exhausted-page initial item read: %v", err)
	}
	if len(flattenTestItems(initial.Thread.Turns)) == 0 || initial.OlderCursor == "" {
		t.Fatalf("exhausted-page initial response = items %d/cursor %q, want nonempty cursor page", len(flattenTestItems(initial.Thread.Turns)), initial.OlderCursor)
	}
	first, err := client.ThreadTurnsList(t.Context(), appwire.ThreadTurnsListParams{
		Ref: ref, ItemLimit: 40, Cursor: initial.OlderCursor,
	})
	if err != nil {
		t.Fatalf("exhausted native first continuation: %v", err)
	}
	if len(flattenTestItems(first.Data)) == 0 || first.NextCursor == "" {
		t.Fatalf("exhausted native first response = items %d/cursor %q, want another hub cursor", len(flattenTestItems(first.Data)), first.NextCursor)
	}
	second, err := client.ThreadTurnsList(t.Context(), appwire.ThreadTurnsListParams{
		Ref: ref, ItemLimit: 40, Cursor: first.NextCursor,
	})
	if err != nil {
		t.Fatalf("exhausted native second continuation: %v", err)
	}
	if second.NextCursor != "" {
		t.Fatalf("exhausted native second cursor = %q, want exhausted", second.NextCursor)
	}
	all := append(flattenTestItems(initial.Thread.Turns), flattenTestItems(first.Data)...)
	all = append(all, flattenTestItems(second.Data)...)
	seen := make(map[string]struct{}, len(all))
	for _, item := range all {
		if _, duplicate := seen[item.Text]; duplicate {
			t.Fatalf("exhausted native duplicate item text %q", item.Text[:min(len(item.Text), 16)])
		}
		seen[item.Text] = struct{}{}
	}
	if len(all) != itemCount {
		t.Fatalf("exhausted native combined item count = %d, want %d", len(all), itemCount)
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].Text < all[j].Text })
	for i, item := range all {
		prefix := fmt.Sprintf("item-%02d-", i)
		if !strings.HasPrefix(item.Text, prefix) {
			t.Fatalf("exhausted native item %d text prefix = %q, want %q", i, item.Text[:min(len(item.Text), 12)], prefix)
		}
	}
}

func TestPackTranscriptItemPageByteFitOwnsContinuation(t *testing.T) {
	const count = 45
	const payloadBytes = 30000
	turn := appwire.Turn{ID: "byte-fit-turn", Status: appwire.TurnStatusCompleted, ItemsView: appwire.TurnItemsViewFull}
	candidates := make([]appitempaging.TranscriptItemCandidate, count)
	for i := range candidates {
		position := appwire.ThreadItemPosition{Entry: 11, Item: uint32(i)}
		item := appwire.ThreadItem{
			Type: "agentMessage", ID: fmt.Sprintf("byte-item-%02d", i), TranscriptKey: fmt.Sprintf("byte-key-%02d", i),
			Position: &position, TurnID: turn.ID, Text: strings.Repeat("x", payloadBytes), Status: appwire.TurnStatusCompleted,
		}
		candidates[i] = appitempaging.TranscriptItemCandidate{TurnID: turn.ID, Turn: turn, Item: item, Position: position, HasEarlierItems: i > 0, HasLaterItems: i+1 < count}
	}
	identity := appitempaging.CursorIdentity{ThreadRef: "local:byte-fit", Incarnation: "byte-fit-incarnation", ProjectionVersion: 1}
	got, err := packThreadReadItemCandidates(transcriptItemCandidateResult{
		Candidates: appitempaging.TranscriptItemWindow{Candidates: candidates}, Identity: identity,
	}, func(response appwire.ThreadReadResponse) (appwire.ThreadReadResponse, error) { return response, nil })
	if err != nil {
		t.Fatalf("byte-fit pack: %v", err)
	}
	initial := flattenTestItems(got.Thread.Turns)
	if len(initial) >= 40 || len(initial) == 0 {
		t.Fatalf("byte-fit initial count = %d, want a nonempty page smaller than count limit 40", len(initial))
	}
	if got.OlderCursor == "" || isDecimalPagingCursor(got.OlderCursor) {
		t.Fatalf("byte-fit cursor = %q, want opaque continuation", got.OlderCursor)
	}
	assertPublicItemPage(t, got.Thread.Turns)
	assertItemPageFitsSoftLimit(t, got)
	before, err := appitempaging.DecodeCursor(got.OlderCursor, identity)
	if err != nil {
		t.Fatalf("byte-fit cursor decode: %v", err)
	}
	if before != candidates[count-len(initial)].Position {
		t.Fatalf("byte-fit cursor owns position %+v, want %+v", before, candidates[count-len(initial)].Position)
	}
	older, hasOlder, err := appitempaging.SelectCandidates(candidates, &before, 40)
	if err != nil {
		t.Fatalf("byte-fit older select: %v", err)
	}
	if hasOlder {
		t.Fatalf("byte-fit older selection unexpectedly has another page: %d candidates", len(older))
	}
	olderResponse, err := packThreadReadItemCandidates(transcriptItemCandidateResult{
		Candidates: appitempaging.TranscriptItemWindow{Candidates: older}, Identity: identity, Exhausted: true,
	}, func(response appwire.ThreadReadResponse) (appwire.ThreadReadResponse, error) { return response, nil })
	if err != nil {
		t.Fatalf("byte-fit older pack: %v", err)
	}
	if olderResponse.OlderCursor != "" {
		t.Fatalf("byte-fit older cursor = %q, want exhausted", olderResponse.OlderCursor)
	}
	olderItems := flattenTestItems(olderResponse.Thread.Turns)
	if len(olderItems) == 0 || len(olderItems)+len(initial) != count {
		t.Fatalf("byte-fit ownership counts = initial %d older %d, want total %d", len(initial), len(olderItems), count)
	}
	for _, item := range initial {
		if containsItem(olderItems, item.ID) {
			t.Fatalf("byte-fit item %q owned by both pages", item.ID)
		}
	}
	wantIDs := make([]string, count)
	for i := range wantIDs {
		wantIDs[i] = fmt.Sprintf("byte-item-%02d", i)
	}
	all := append(append([]appwire.ThreadItem(nil), olderItems...), initial...)
	sort.SliceStable(all, func(i, j int) bool { return all[i].Position.Item < all[j].Position.Item })
	if !slices.Equal(itemIDs(all), wantIDs) {
		t.Fatalf("byte-fit IDs = %v, want independent fixture IDs %v", itemIDs(all), wantIDs)
	}
}

func TestHubRPCItemReadLiveEmptyUsesSavedPastFallback(t *testing.T) {
	cfg, params := seedBoundedPastThread(t)
	params.ItemLimit = 40
	params.ItemLimit = 0
	ref, err := appwire.ParseRef(params.Ref)
	if err != nil {
		t.Fatalf("parse saved ref: %v", err)
	}
	live := &localEmptyItemRPCSource{threadID: ref.ThreadID}
	sources := appsource.NewRegistry()
	sources.Add(live)
	server := newHubAppServer(cfg, sources)

	value, err := server.Router().Dispatch(t.Context(), appwire.Request{
		ID: appwire.NewIntID(1), Method: appwire.MethodThreadRead, Params: mustPagingJSON(t, params),
	})
	if err != nil {
		t.Fatalf("live-empty saved fallback read: %v", err)
	}
	response, ok := value.(appwire.ThreadReadResponse)
	if !ok {
		t.Fatalf("live-empty saved fallback = %T, want ThreadReadResponse", value)
	}
	items := flattenTestItems(response.Thread.Turns)
	if len(items) == 0 || len(items) > appwire.TranscriptItemPageLimit {
		t.Fatalf("live-empty saved fallback items = %d, want 1..%d", len(items), appwire.TranscriptItemPageLimit)
	}
	if response.OlderCursor == "" {
		t.Fatal("live-empty saved fallback omitted older cursor")
	}
	if live.candidateReadCalls != 0 {
		t.Fatalf("live-empty saved fallback candidate reads = %d, want response/past-derived path", live.candidateReadCalls)
	}
	initialIDs := map[string]bool{}
	minInitialEntry := ^uint64(0)
	for _, item := range items {
		initialIDs[item.ID] = true
		if item.Position == nil {
			t.Fatalf("live-empty saved fallback item %q has no position", item.ID)
		}
		if item.Position.Entry < minInitialEntry {
			minInitialEntry = item.Position.Entry
		}
	}
	listValue, err := server.Router().Dispatch(t.Context(), appwire.Request{
		ID: appwire.NewIntID(2), Method: appwire.MethodThreadTurnsList,
		Params: mustPagingJSON(t, appwire.ThreadTurnsListParams{
			Ref: params.Ref, ItemLimit: 40, Cursor: response.OlderCursor,
		}),
	})
	if err != nil {
		t.Fatalf("saved turns/list continuation: %v", err)
	}
	listResponse, ok := listValue.(appwire.ThreadTurnsListResponse)
	if !ok {
		t.Fatalf("saved turns/list continuation = %T, want ThreadTurnsListResponse", listValue)
	}
	olderItems := flattenTestItems(listResponse.Data)
	if len(olderItems) == 0 {
		t.Fatal("saved turns/list continuation returned no older items")
	}
	if live.candidateListCalls != 1 {
		t.Fatalf("saved turns/list continuation candidate lists = %d, want 1", live.candidateListCalls)
	}
	for _, item := range olderItems {
		if initialIDs[item.ID] {
			t.Fatalf("saved turns/list continuation repeated initial item %q", item.ID)
		}
		if item.Position == nil || item.Position.Entry >= minInitialEntry {
			t.Fatalf("saved turns/list item %q position = %+v, want before initial entry %d", item.ID, item.Position, minInitialEntry)
		}
	}
}

func TestHubRPCItemWindowLiveEmptyUsesSavedPastFallback(t *testing.T) {
	cfg, params := seedBoundedPastThread(t)
	params.ItemLimit = 0
	params.TurnWindow = &appwire.ThreadTurnWindow{Latest: 200}
	params.WindowBudgetBytes = 1
	ref, err := appwire.ParseRef(params.Ref)
	if err != nil {
		t.Fatalf("parse saved ref: %v", err)
	}
	live := &localEmptyItemRPCSource{threadID: ref.ThreadID}
	sources := appsource.NewRegistry()
	sources.Add(live)
	server := newHubAppServer(cfg, sources)

	value, err := server.Router().Dispatch(t.Context(), appwire.Request{
		ID: appwire.NewIntID(1), Method: appwire.MethodThreadRead, Params: mustPagingJSON(t, params),
	})
	if err != nil {
		t.Fatalf("live-empty saved window fallback read: %v", err)
	}
	response, ok := value.(appwire.ThreadReadResponse)
	if !ok {
		t.Fatalf("live-empty saved window fallback = %T, want ThreadReadResponse", value)
	}
	if response.Window == nil {
		t.Fatalf("live-empty saved window fallback = %+v, want window metadata", response)
	}
	if response.Window.AppliedBy != transcriptWindowAppliedBySavedIndex || response.Window.WithheldTurns == 0 ||
		response.Window.TrimmedEnd != "oldest" || response.Window.ContinuationCursor == "" {
		t.Fatalf("live-empty saved window metadata = %+v, want saved oldest-trimmed continuation", response.Window)
	}
	if response.OlderCursor != "" {
		t.Fatalf("live-empty saved window older cursor = %q, want window continuation only", response.OlderCursor)
	}
}

// When the live source has nothing, a cursorless before pages the saved
// transcript, under the saved index's own identity: the page names the same
// snapshot the saved read did, so a client that read the saved transcript
// merges it, and one that read the live daemon (another incarnation) discards
// it and re-reads, as it would a stale cursor.
func TestHubRPCItemTurnsListCursorlessBeforeFallsBackToTheSavedTranscript(t *testing.T) {
	cfg, params := seedBoundedPastThread(t)
	params.ItemLimit = 0
	ref, err := appwire.ParseRef(params.Ref)
	if err != nil {
		t.Fatalf("parse saved ref: %v", err)
	}
	live := &localEmptyItemRPCSource{threadID: ref.ThreadID}
	sources := appsource.NewRegistry()
	sources.Add(live)
	server := newHubAppServer(cfg, sources)
	value, err := server.Router().Dispatch(t.Context(), appwire.Request{
		ID: appwire.NewIntID(1), Method: appwire.MethodThreadRead, Params: mustPagingJSON(t, params),
	})
	if err != nil {
		t.Fatalf("saved read: %v", err)
	}
	read := value.(appwire.ThreadReadResponse)
	items := flattenTestItems(read.Thread.Turns)
	if len(items) == 0 || items[0].Position == nil || read.Snapshot == nil {
		t.Fatalf("saved read = %+v, want positioned items and a snapshot", read)
	}
	listValue, err := server.Router().Dispatch(t.Context(), appwire.Request{
		ID: appwire.NewIntID(2), Method: appwire.MethodThreadTurnsList,
		Params: mustPagingJSON(t, appwire.ThreadTurnsListParams{Ref: params.Ref, ItemLimit: 5, Before: items[0].Position}),
	})
	if err != nil {
		t.Fatalf("cursorless saved page: %v", err)
	}
	page := listValue.(appwire.ThreadTurnsListResponse)
	older := flattenTestItems(page.Data)
	if len(older) == 0 {
		t.Fatal("cursorless saved page returned nothing")
	}
	for _, item := range older {
		if item.Position == nil || item.Position.Entry >= items[0].Position.Entry {
			t.Fatalf("cursorless saved page item %q at %+v, want before %+v", item.ID, item.Position, items[0].Position)
		}
	}
	if page.Snapshot == nil || page.Snapshot.Incarnation != read.Snapshot.Incarnation {
		t.Fatalf("cursorless saved page snapshot = %+v, want the saved read's %+v", page.Snapshot, read.Snapshot)
	}
}

func TestHubRPCStoppedHistoryPagesLaterThroughSavedIndex(t *testing.T) {
	cfg, params := seedBoundedPastThread(t)
	server := newHubAppServer(cfg, appsource.NewRegistry())
	router := server.Router()
	readValue, err := router.Dispatch(t.Context(), appwire.Request{
		ID: appwire.NewIntID(1), Method: appwire.MethodThreadHistoryRead, Params: mustPagingJSON(t, params),
	})
	if err != nil {
		t.Fatalf("stopped session read: %v", err)
	}
	read := readValue.(appwire.ThreadHistoryReadResponse)
	if read.ServedFrom != "saved-index" || read.Snapshot == nil {
		t.Fatal("expected a known saved index with no daemon")
	}
	if !read.Thread.Evener.Capabilities.WindowRead {
		t.Fatal("saved history did not advertise the turn-window reads needed to page forward")
	}

	latest := flattenTestItems(read.Thread.Turns)
	if len(latest) == 0 || latest[0].Position == nil {
		t.Fatal("stopped session has no positioned latest history")
	}
	pageValue, err := router.Dispatch(t.Context(), appwire.Request{
		ID: appwire.NewIntID(2), Method: appwire.MethodThreadHistoryTurnsList,
		Params: mustPagingJSON(t, appwire.ThreadTurnsListParams{Ref: params.Ref, ItemLimit: 5, Before: latest[0].Position}),
	})
	if err != nil {
		t.Fatalf("historical page in the stopped session: %v", err)
	}
	page := pageValue.(appwire.ThreadHistoryTurnsListResponse)
	older := flattenTestItems(page.Data)
	if len(older) == 0 || page.Snapshot == nil {
		t.Fatal("stopped session has no positioned older history")
	}
	tail := older[len(older)-1]
	if tail.Position == nil {
		t.Fatal("historical window tail has no position")
	}
	forward := params
	forward.TurnWindow = &appwire.ThreadTurnWindow{Since: tail.TurnID, Limit: 2}
	forwardValue, err := router.Dispatch(t.Context(), appwire.Request{
		ID: appwire.NewIntID(3), Method: appwire.MethodThreadHistoryRead, Params: mustPagingJSON(t, forward),
	})
	if err != nil {
		t.Fatalf("forward turn read from the saved history: %v", err)
	}
	hints := forwardValue.(appwire.ThreadHistoryReadResponse)
	newer := flattenTestItems(hints.Thread.Turns)
	if len(newer) == 0 || newer[0].Position == nil || newer[0].Position.Entry <= tail.Position.Entry || hints.Snapshot == nil {
		t.Fatal("forward turn read did not return a genuine later boundary")
	}
	source := hints.Snapshot.Incarnation
	if decoded, ok := appwire.ThreadWindowSourceIncarnation(source); ok {
		source = decoded
	}
	if source != page.Snapshot.Incarnation || hints.Snapshot.Length != page.Snapshot.Length {
		t.Fatal("forward turn read did not describe the same saved history")
	}
	laterValue, err := router.Dispatch(t.Context(), appwire.Request{
		ID: appwire.NewIntID(4), Method: appwire.MethodThreadHistoryTurnsList,
		Params: mustPagingJSON(t, appwire.ThreadTurnsListParams{Ref: params.Ref, ItemLimit: 5, Before: newer[0].Position}),
	})
	if err != nil {
		t.Fatalf("page ending at the later saved boundary: %v", err)
	}
	later := laterValue.(appwire.ThreadHistoryTurnsListResponse)
	if !slices.ContainsFunc(flattenTestItems(later.Data), func(item appwire.ThreadItem) bool {
		return item.TranscriptKey == tail.TranscriptKey && item.Position != nil && *item.Position == *tail.Position
	}) {
		t.Fatal("page at the later boundary did not overlap the historical window")
	}
}

func TestHubRPCItemTurnsListLiveEmptyWithoutSavedReturnsLivePage(t *testing.T) {
	live := &localEmptyItemRPCSource{threadID: "no-saved-item-page"}
	sources := appsource.NewRegistry()
	sources.Add(live)
	server := newHubAppServer(hubcore.WebConfig{}, sources)
	_, err := server.Router().Dispatch(t.Context(), appwire.Request{
		ID: appwire.NewIntID(1), Method: appwire.MethodThreadTurnsList,
		Params: mustPagingJSON(t, appwire.ThreadTurnsListParams{Ref: "local:no-saved-item-page", ItemLimit: 40}),
	})
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInvalidParams || wireErr.Message != "cursor or before is required for thread/turns/list" {
		t.Fatalf("empty transcript-list validation = %T %v, want required-cursor invalid params", err, err)
	}
	if live.candidateListCalls != 0 {
		t.Fatalf("live-empty turns/list candidate lists = %d, want no lookup", live.candidateListCalls)
	}
}

func TestHubRPCItemTurnsListLegacyZeroItemTurnDoesNotUseSavedFallback(t *testing.T) {
	for _, tc := range []struct {
		name         string
		corruptSaved bool
	}{
		{name: "saved page"},
		{name: "saved error", corruptSaved: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, readParams := seedBoundedPastThread(t)
			readParams.ItemLimit = 40
			readParams.ItemLimit = 0
			savedRead, found, err := pastThreadItemReadResponse(t.Context(), cfg, readParams)
			if err != nil || !found || savedRead.OlderCursor == "" {
				t.Fatalf("saved item cursor fixture = (found %v, cursor %q, err %v), want saved continuation", found, savedRead.OlderCursor, err)
			}
			params := appwire.ThreadTurnsListParams{
				Ref:       readParams.Ref,
				ItemLimit: 40, Cursor: savedRead.OlderCursor,
			}
			if tc.corruptSaved {
				ref, parseErr := appwire.ParseRef(readParams.Ref)
				if parseErr != nil {
					t.Fatal(parseErr)
				}
				entry, ok := cfg.Past.Find(ref.ThreadID)
				if !ok {
					t.Fatal("saved entry fixture missing")
				}
				path := filepath.Join(entry.StateDir, "sessions", entry.Row().ID+".transcript.jsonl")
				if writeErr := os.WriteFile(path, []byte(`{"kind":"header","format_version":1}`+"\n"), 0o644); writeErr != nil {
					t.Fatal(writeErr)
				}
				if _, ok, savedErr := pastThreadTurnsList(t.Context(), cfg, params); !ok || savedErr == nil {
					t.Fatalf("corrupt saved fixture = (found %v, err %v), want saved error", ok, savedErr)
				}
			}

			ref, err := appwire.ParseRef(readParams.Ref)
			if err != nil {
				t.Fatal(err)
			}
			live := &legacyItemListRPCSource{
				id: "local",
				read: appwire.ThreadReadResponse{Thread: appwire.Thread{
					ID: ref.ThreadID, SessionID: ref.ThreadID, Source: "local", Evener: appwire.EvenerThread{Ref: readParams.Ref},
				}},
				list: appwire.ThreadTurnsListResponse{Data: []appwire.Turn{{ID: "live-zero-items", ItemsView: appwire.TurnItemsViewFull}}},
			}
			sources := appsource.NewRegistry()
			sources.Add(live)
			server := newHubAppServer(cfg, sources)
			value, err := server.Router().Dispatch(t.Context(), appwire.Request{
				ID: appwire.NewIntID(1), Method: appwire.MethodThreadTurnsList, Params: mustPagingJSON(t, params),
			})
			if err != nil {
				t.Fatalf("legacy zero-item page: %v", err)
			}
			response, ok := value.(appwire.ThreadTurnsListResponse)
			if !ok {
				t.Fatalf("legacy zero-item page = %T, want ThreadTurnsListResponse", value)
			}
			if len(response.Data) != 0 || response.NextCursor != "" {
				t.Fatalf("zero-item page = (turns %d, cursor %q), want exhausted successful empty live page", len(response.Data), response.NextCursor)
			}
			if live.listCalls != 1 {
				t.Fatalf("legacy ListTurns calls = %d, want 1", live.listCalls)
			}
		})
	}
}

func TestHubRPCItemTurnsListRequiresCursorBeforeSourceLookup(t *testing.T) {
	const wantMessage = "cursor or before is required for thread/turns/list"
	server := newHubAppServer(hubcore.WebConfig{}, appsource.NewRegistry())
	_, err := server.Router().Dispatch(t.Context(), appwire.Request{
		ID: appwire.NewIntID(1), Method: appwire.MethodThreadTurnsList,
		Params: mustPagingJSON(t, appwire.ThreadTurnsListParams{
			Ref: "local:missing", ItemLimit: 4,
		}),
	})
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInvalidParams || wireErr.Message != wantMessage {
		t.Fatalf("empty item cursor hub validation = %T %v, want code %d message %q before lookup", err, err, appwire.CodeInvalidParams, wantMessage)
	}
}

type localEmptyItemRPCSource struct {
	relayLifecycleSource
	threadID           string
	candidateReadCalls int
	candidateListCalls int
}

func (*localEmptyItemRPCSource) ID() string { return "local" }

func (*localEmptyItemRPCSource) RelayOnThreadRead() bool { return false }

func (s *localEmptyItemRPCSource) ReadThread(context.Context, appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	return appwire.ThreadReadResponse{Thread: appwire.Thread{
		ID: s.threadID, SessionID: s.threadID, Source: "local", Evener: appwire.EvenerThread{Ref: "local:" + s.threadID},
		Turns: []appwire.Turn{{ID: "live-in-progress", Status: appwire.TurnStatusInProgress, ItemsView: appwire.TurnItemsViewFull}},
	}}, nil
}

func (s *localEmptyItemRPCSource) ReadItemCandidates(context.Context, appwire.ThreadReadParams) (appsource.ItemCandidateResult, error) {
	s.candidateReadCalls++
	return appsource.ItemCandidateResult{Exhausted: true}, nil
}

func (s *localEmptyItemRPCSource) ListItemCandidates(context.Context, appwire.ThreadTurnsListParams) (appsource.ItemCandidateResult, error) {
	s.candidateListCalls++
	return appsource.ItemCandidateResult{Exhausted: true}, nil
}

type rpcAtomicPagingFixture struct {
	appsource.Source
	candidateSource appsource.ItemCandidateSource
	id              string
	candidates      []appitempaging.TranscriptItemCandidate
	expectedIDs     []string
	paths           *[]string
	replace         func()
}

func newRPCAtomicPagingFixture(t *testing.T, sourceKind, ref string) *rpcAtomicPagingFixture {
	t.Helper()
	candidates := atomicPagingCandidates(sourceKind)
	paths := []string{}
	var source appsource.Source
	var candidateSource appsource.ItemCandidateSource
	var replace func()
	switch sourceKind {
	case "live-daemon":
		source, candidateSource, replace = newRealLocalPagingSource(t, sourceKind, ref, candidates, appwire.ThreadStatusActive, &paths)
	case "ended-local":
		source, candidateSource, replace = newRealLocalPagingSource(t, sourceKind, ref, candidates, appwire.ThreadStatusClosed, &paths)
	default:
		t.Fatalf("unknown source kind %q", sourceKind)
	}
	fixture := &rpcAtomicPagingFixture{
		Source: source, candidateSource: candidateSource, id: pagingSourceID(sourceKind),
		candidates: candidates, expectedIDs: independentAtomicProjection(), paths: &paths, replace: replace,
	}
	return fixture
}

func (s *rpcAtomicPagingFixture) ID() string { return s.id }

func (s *rpcAtomicPagingFixture) replaceIncarnation() {
	s.replace()
}

func (s *rpcAtomicPagingFixture) ReadItemCandidates(ctx context.Context, params appwire.ThreadReadParams) (appsource.ItemCandidateResult, error) {
	return s.candidateSource.ReadItemCandidates(ctx, params)
}

func (s *rpcAtomicPagingFixture) ListItemCandidates(ctx context.Context, params appwire.ThreadTurnsListParams) (appsource.ItemCandidateResult, error) {
	return s.candidateSource.ListItemCandidates(ctx, params)
}

func (s *rpcAtomicPagingFixture) ItemCandidatesFromRead(ctx context.Context, params appwire.ThreadReadParams, response appwire.ThreadReadResponse) (appsource.ItemCandidateResult, error) {
	responseSource, ok := s.Source.(appsource.ItemReadCandidateSource)
	if !ok {
		return appsource.ItemCandidateResult{}, fmt.Errorf("production source %T has no response candidate seam", s.Source)
	}
	return responseSource.ItemCandidatesFromRead(ctx, params, response)
}

func pagingSourceID(string) string {
	return "local"
}

func newRealLocalPagingSource(
	t *testing.T,
	sourceKind, ref string,
	candidates []appitempaging.TranscriptItemCandidate,
	status string,
	paths *[]string,
) (*appsource.LocalDaemonSource, appsource.ItemCandidateSource, func()) {
	t.Helper()
	server := appserver.NewServer(appserver.ServerConfig{ServerName: sourceKind, SourceID: "local"})
	turn := wirePagingTurn(candidates)
	thread := appwire.Thread{ID: "paging-thread", SessionID: "paging-thread", Source: "local", CWD: "/tmp/paging", Evener: appwire.EvenerThread{Ref: ref}, Status: appwire.ThreadStatus{Type: status}, Turns: []appwire.Turn{turn}}
	nativeCursor, err := appitempaging.EncodeCursor(appitempaging.CursorIdentity{ThreadRef: "native:" + ref, Incarnation: "native", ProjectionVersion: 1}, candidates[0].Position)
	if err != nil {
		t.Fatal(err)
	}
	appserver.HandleTyped(server.Router(), appwire.MethodThreadRead, func(_ context.Context, _ appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		*paths = append(*paths, sourceKind+".read")
		return appwire.ThreadReadResponse{Thread: thread, OlderCursor: nativeCursor}, nil
	})
	nativeCalls := 0
	appserver.HandleTyped(server.Router(), appwire.MethodThreadTurnsList, func(_ context.Context, _ appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
		nativeCalls++
		*paths = append(*paths, sourceKind+".list")
		return appwire.ThreadTurnsListResponse{Data: []appwire.Turn{turn}}, nil
	})
	httpServer := httptest.NewServer(http.HandlerFunc(server.ServeWebSocket))
	t.Cleanup(httpServer.Close)
	entry := rendezvous.Entry{
		Protocol: appwire.ProtocolVersion, Endpoint: "ws" + httpServer.URL[len("http"):], SourceID: "local",
		ThreadID: "paging-thread", SessionID: "paging-thread", WorkspaceRef: ref,
		InstanceID: "instance-1", HubToken: "paging-token",
	}
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{{Entry: entry, Status: status}}
	}, httpServer.Client())
	return source, source, func() { entry.InstanceID = "instance-2" }
}

func wirePagingTurn(candidates []appitempaging.TranscriptItemCandidate) appwire.Turn {
	items := make([]appwire.ThreadItem, len(candidates))
	for i, candidate := range candidates {
		items[i] = candidate.Item
	}
	return appwire.Turn{ID: "turn_shared", Status: appwire.TurnStatusCompleted, ItemsView: appwire.TurnItemsViewFragment, Items: items}
}

func (s *rpcAtomicPagingFixture) sourcePathCalls() []string {
	return append([]string(nil), (*s.paths)...)
}

func pagingPathCounts(paths []string) map[string]int {
	counts := make(map[string]int)
	for _, path := range paths {
		counts[path]++
	}
	return counts
}

func assertConcreteSourcePaths(t *testing.T, sourceKind string, paths []string) {
	t.Helper()
	if len(paths) < 2 || paths[0] != sourceKind+".read" {
		t.Fatalf("source endpoint path calls = %v, want concrete %s read followed by paging", paths, sourceKind)
	}
	wantList := sourceKind + ".list"
	for _, path := range paths {
		if path != sourceKind+".read" && path != wantList {
			t.Fatalf("source endpoint path calls = %v, contains non-native path %q", paths, path)
		}
		if path == wantList {
			return
		}
	}
	t.Fatalf("source endpoint path calls = %v, want native %s endpoint", paths, wantList)
}
func (s *rpcAtomicPagingFixture) hasConcreteBoundary() bool {
	if len(s.candidates) < 41 {
		return false
	}
	// The hub's item-limit boundary is between candidates 4 and 5: the older
	// page owns the call, while the initial page owns its result. Keep the
	// adjacent position, entry, and turn checks tied to that actual cursor
	// boundary rather than to an unrelated pair later in the fixture.
	left, right := s.candidates[4], s.candidates[5]
	return left.TurnID != "" && left.TurnID == right.TurnID && left.Position.Entry == right.Position.Entry && left.Position.Item+1 == right.Position.Item
}

func atomicPagingCandidates(sourceKind string) []appitempaging.TranscriptItemCandidate {
	turn := appwire.Turn{ID: "turn_shared", Status: appwire.TurnStatusCompleted, ItemsView: appwire.TurnItemsViewFull}
	candidates := make([]appitempaging.TranscriptItemCandidate, 45)
	for i := range candidates {
		position := appwire.ThreadItemPosition{Entry: 7, Item: uint32(i)}
		item := appwire.ThreadItem{
			Type: "agentMessage", ID: fmt.Sprintf("item-%02d", i), TranscriptKey: fmt.Sprintf("%s-key-%02d", sourceKind, i),
			Position: &position, TurnID: turn.ID, Text: fmt.Sprintf("message-%02d", i), Status: appwire.TurnStatusCompleted,
		}
		if i == 4 {
			item = appwire.ThreadItem{Type: "commandExecution", ID: "item_tool_call", TranscriptKey: sourceKind + "-tool-call", Position: &position, TurnID: turn.ID, ToolName: "shell", CallID: "tool", ArgumentsJSON: `{"command":"printf paging"}`, Status: appwire.TurnStatusCompleted}
		}
		if i == 5 {
			item = appwire.ThreadItem{Type: "commandExecution", ID: "item_tool_result_tool", TranscriptKey: sourceKind + "-tool-result", Position: &position, TurnID: turn.ID, ToolName: "shell", CallID: "tool", Output: "paging complete", Status: appwire.TurnStatusCompleted}
		}
		candidates[i] = appitempaging.TranscriptItemCandidate{TurnID: turn.ID, Turn: turn, Item: item, Position: position, HasEarlierItems: i > 0, HasLaterItems: i+1 < len(candidates)}
	}
	return candidates
}

func independentAtomicProjection() []string {
	return []string{
		"item-00", "item-01", "item-02", "item-03", "item_tool_call", "item_tool_result_tool",
		"item-06", "item-07", "item-08", "item-09", "item-10", "item-11", "item-12", "item-13", "item-14", "item-15", "item-16", "item-17", "item-18", "item-19", "item-20", "item-21", "item-22", "item-23", "item-24", "item-25", "item-26", "item-27", "item-28", "item-29", "item-30", "item-31", "item-32", "item-33", "item-34", "item-35", "item-36", "item-37", "item-38", "item-39", "item-40", "item-41", "item-42", "item-43", "item-44",
	}
}

func assertPublicItemPage(t *testing.T, turns []appwire.Turn) {
	t.Helper()
	encoded, err := json.Marshal(turns)
	if err != nil {
		t.Fatal(err)
	}
	public := string(encoded)
	for _, forbidden := range []string{"Candidates", "Identity", "Exhausted", "Incarnation", "candidate"} {
		if strings.Contains(public, forbidden) {
			t.Fatalf("public page leaked internal %q: %s", forbidden, public)
		}
	}
	if !strings.Contains(public, `"position"`) || !strings.Contains(public, `"transcriptKey"`) || !strings.Contains(public, `"id"`) || !strings.Contains(public, `"itemsView":"fragment"`) {
		t.Fatalf("public page omitted item position/identity or fragment flags: %s", public)
	}
}

func assertItemPageFitsSoftLimit(t *testing.T, response any) {
	t.Helper()
	encoded, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) > transcriptRPCResultSoftLimit {
		t.Fatalf("item page response bytes = %d, want <= %d", len(encoded), transcriptRPCResultSoftLimit)
	}
}

func mustPagingJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
func isDecimalPagingCursor(cursor string) bool { _, err := strconv.Atoi(cursor); return err == nil }
func itemIDs(items []appwire.ThreadItem) []string {
	out := make([]string, len(items))
	for i, item := range items {
		out[i] = item.ID
	}
	return out
}
func uniquePagingStrings(values []string) []string {
	seen := map[string]struct{}{}
	for _, value := range values {
		seen[value] = struct{}{}
	}
	out := make([]string, 0, len(seen))
	for value := range seen {
		out = append(out, value)
	}
	return out
}
func slicesEqual(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}
func containsItem(items []appwire.ThreadItem, id string) bool {
	for _, item := range items {
		if item.ID == id {
			return true
		}
	}
	return false
}
func itemByID(items []appwire.ThreadItem, id string) appwire.ThreadItem {
	for _, item := range items {
		if item.ID == id {
			return item
		}
	}
	return appwire.ThreadItem{}
}
func containsTurnItem(turns []appwire.Turn, turnID, itemID string) bool {
	for _, turn := range turns {
		if turn.ID == turnID {
			for _, item := range turn.Items {
				if item.ID == itemID {
					return true
				}
			}
		}
	}
	return false
}
func hasCrossBoundaryEntry(candidates []appitempaging.TranscriptItemCandidate, initial []appwire.Turn, all []appwire.ThreadItem) bool {
	if len(candidates) < 6 || len(initial) == 0 || len(all) <= len(initial) {
		return false
	}
	left, right := candidates[4], candidates[5]
	if left.Position.Entry != right.Position.Entry || left.TurnID != right.TurnID || left.Position.Item+1 != right.Position.Item {
		return false
	}
	return containsItem(flattenTestItems(initial), right.Item.ID) && containsItem(all, left.Item.ID)
}

// serveDaemonTranscript makes daemon serve sessionID from a transcript at path
// holding texts as user inputs, replacing whatever the file held: a rewritten
// transcript is a new history incarnation.
func serveDaemonTranscript(t *testing.T, daemon *daemonserver.Server, sessionID, path string, texts []string) {
	t.Helper()
	_ = os.Remove(path)
	writer, err := transcript.NewWriterNoSync(path, transcript.Header{SessionID: sessionID})
	if err != nil {
		t.Fatal(err)
	}
	writer.SyncInterval = time.Hour
	for _, text := range texts {
		if _, err := writer.Record(schema.NewTurn(schema.TurnUserInput, llm.User(text)), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	prepared, err := daemonserver.PrepareAppIdentityForRef("local", sessionID, "local:"+sessionID, path)
	if err != nil {
		t.Fatal(err)
	}
	daemon.ReplaceAppIdentity(prepared.WithBootGeneration("1"), nil)
	t.Cleanup(daemon.Close)
}

// newPagingHub serves a real daemon transcript holding texts from a hub and
// returns the daemon, a client initialized against the hub, and the
// transcript reference.
func newPagingHub(t *testing.T, texts []string) (*daemonserver.Server, *appwire.Client, string) {
	t.Helper()
	const sessionID = "paging-hub-session"
	ref := "local:" + sessionID
	daemon := daemonserver.NewServer(daemonserver.ServerConfig{HubToken: "paging-token"})
	serveDaemonTranscript(t, daemon, sessionID, filepath.Join(t.TempDir(), sessionID+".transcript.jsonl"), texts)
	daemonHTTP := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	t.Cleanup(daemonHTTP.Close)

	runDir := t.TempDir()
	writeRendezvous(t, runDir, rendezvous.Entry{
		Protocol: appwire.ProtocolVersion, Endpoint: "ws" + daemonHTTP.URL[len("http"):], SourceID: "local",
		ThreadID: sessionID, SessionID: sessionID, WorkspaceRef: ref, InstanceID: "instance-1", HubToken: "paging-token",
	})
	roster := hubcore.NewRoster(runDir, nil)
	roster.Refresh()
	hub := newHubRPCTestServer(t, testWebConfig(t, hubcore.WebConfig{RunDir: runDir, Roster: roster}))
	t.Cleanup(hub.Close)
	client := dialHubRPCInitialized(t, hub)
	return daemon, client, ref
}

// TestHubRPCRealLocalReadCarriesTheDaemonHistoryIdentity pins what the hub
// passes through from a v6 daemon's history reads: the boot generation,
// epoch and snapshot identity the client merges or replaces by, on the
// latest window and on every backfill page, and the read's request
// generation.
func TestHubRPCRealLocalReadCarriesTheDaemonHistoryIdentity(t *testing.T) {
	client, ref := realDaemonBehindHub(t, "daemon-history-identity", 45)

	initial, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{
		Ref: ref, IncludeTurns: true, Subscribe: true, ItemLimit: 40, RequestGeneration: 5,
	})
	if err != nil {
		t.Fatalf("initial read: %v", err)
	}
	if initial.RequestGeneration != 5 {
		t.Fatalf("requestGeneration = %d, want the request's 5", initial.RequestGeneration)
	}
	if initial.BootGeneration == "" || initial.BootGeneration == appwire.DaemonlessBootGeneration || initial.Snapshot == nil || initial.Authoritative {
		t.Fatalf("live read identity = boot %q snapshot %+v authoritative %v, want the daemon's numeric generation and snapshot, not authoritative",
			initial.BootGeneration, initial.Snapshot, initial.Authoritative)
	}
	page, err := client.ThreadTurnsList(t.Context(), appwire.ThreadTurnsListParams{Ref: ref, ItemLimit: 40, Cursor: initial.OlderCursor})
	if err != nil {
		t.Fatalf("backfill page: %v", err)
	}
	if page.BootGeneration != initial.BootGeneration || page.Epoch != initial.Epoch || page.Snapshot == nil || page.Snapshot.Incarnation != initial.Snapshot.Incarnation {
		t.Fatalf("backfill page identity = boot %q epoch %d snapshot %+v, want the daemon's %q %d %+v",
			page.BootGeneration, page.Epoch, page.Snapshot, initial.BootGeneration, initial.Epoch, *initial.Snapshot)
	}
	older := flattenTestItems(page.Data)
	if len(older) == 0 || older[0].Position == nil {
		t.Fatal("backfill page has no positioned items")
	}
	tail := older[0]
	params := appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemsView: "full", ItemLimit: 40,
		TurnWindow: &appwire.ThreadTurnWindow{Since: tail.TurnID, Limit: 2}}
	hints, err := client.ThreadHistoryRead(t.Context(), params)
	if err != nil {
		t.Fatalf("forward turn hints: %v", err)
	}
	if hints.Snapshot == nil || hints.BootGeneration != page.BootGeneration || hints.Epoch != page.Epoch {
		t.Fatal("forward hints do not describe the same live daemon generation")
	}
	source := hints.Snapshot.Incarnation
	for strings.HasPrefix(source, "window1.") {
		unwrapped, ok := appwire.ThreadWindowSourceIncarnation(source)
		if !ok {
			t.Fatal("forward snapshot has a malformed view incarnation")
		}
		source = unwrapped
	}
	if source != page.Snapshot.Incarnation || hints.Snapshot.Length != page.Snapshot.Length {
		t.Fatalf("forward snapshot source = %q, want item-page incarnation %q", source, page.Snapshot.Incarnation)
	}
	newer := flattenTestItems(hints.Thread.Turns)
	if len(newer) == 0 || newer[0].Position == nil || newer[0].Position.Entry <= tail.Position.Entry {
		t.Fatal("forward hint did not supply a newer boundary")
	}
	later, err := client.ThreadHistoryTurnsList(t.Context(), appwire.ThreadTurnsListParams{
		Ref: ref, ItemsView: "full", ItemLimit: 40, Before: newer[0].Position,
	})
	if err != nil {
		t.Fatalf("page at forward boundary: %v", err)
	}
	if later.Snapshot == nil || *later.Snapshot != *page.Snapshot ||
		!slices.ContainsFunc(flattenTestItems(later.Data), func(item appwire.ThreadItem) bool {
			return item.TranscriptKey == tail.TranscriptKey && item.Position != nil && *item.Position == *tail.Position
		}) {
		t.Fatal("forward boundary did not return an overlapping page")
	}
}

// realDaemonBehindHub serves a session of n items (item-00, item-01, ...) from a
// real daemon behind a hub, and returns a client initialized against the hub.
func realDaemonBehindHub(t *testing.T, sessionID string, n int) (*appwire.Client, string) {
	t.Helper()
	ref := "local:" + sessionID
	daemon := daemonserver.NewServer(daemonserver.ServerConfig{HubToken: "paging-token"})
	var inputs []string
	for i := range n {
		inputs = append(inputs, fmt.Sprintf("item-%02d", i))
	}
	serveDaemonTranscript(t, daemon, sessionID, filepath.Join(t.TempDir(), sessionID+".transcript.jsonl"), inputs)
	daemonHTTP := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	t.Cleanup(daemonHTTP.Close)

	runDir := t.TempDir()
	writeRendezvous(t, runDir, rendezvous.Entry{
		PID: os.Getpid(), Protocol: appwire.ProtocolVersion, Endpoint: "ws" + daemonHTTP.URL[len("http"):], SourceID: "local",
		ThreadID: sessionID, SessionID: sessionID, WorkspaceRef: ref, InstanceID: "instance-1", HubToken: "paging-token",
	})
	roster := hubcore.NewRoster(runDir, &hubcore.StatusProber{})
	roster.Refresh()
	hub := newHubRPCTestServer(t, testWebConfig(t, hubcore.WebConfig{RunDir: runDir, Roster: roster}))
	t.Cleanup(hub.Close)
	client := dialHubRPCInitialized(t, hub)
	return client, ref
}

// itemPosition is the position of the item whose text is text, or nil.
func itemPosition(turns []appwire.Turn, text string) *appwire.ThreadItemPosition {
	var position *appwire.ThreadItemPosition
	for _, item := range flattenTestItems(turns) {
		if item.Text == text {
			position = item.Position
		}
	}
	return position
}

// itemTexts is the texts of the items in turns, in order.
func itemTexts(turns []appwire.Turn) []string {
	var texts []string
	for _, item := range flattenTestItems(turns) {
		texts = append(texts, item.Text)
	}
	return texts
}

// assertHubStaleCursor fails unless err is a typed stale-cursor wire error,
// whether the hub handed it back decoded or as raw JSON data.
func assertHubStaleCursor(t *testing.T, what string, err error) {
	t.Helper()
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) {
		t.Fatalf("%s: error = %T %v, want typed stale cursor", what, err, err)
	}
	stale := false
	switch data := wireErr.Data.(type) {
	case appwire.ErrorData:
		stale = data.EvenerErrorInfo == appwire.ErrorTranscriptItemCursorStale
	case map[string]any:
		stale = data["evenerErrorInfo"] == string(appwire.ErrorTranscriptItemCursorStale)
	}
	if !stale {
		t.Fatalf("%s: error = %v data %#v, want stale cursor", what, err, wireErr.Data)
	}
}

// The whole session fits one page, so the phone's first read held it all and
// it has no cursor: the hub serves a cursorless before from its snapshot.
// A client pages a trimmed window back only from a hub that says it can: the
// hub's own threads advertise pageBefore on their read.
func TestHubRPCLocalThreadReadAdvertisesPageBefore(t *testing.T) {
	client, ref := realDaemonBehindHub(t, "turns-list-page-before", 3)
	read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemLimit: 10})
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !read.Thread.Evener.Capabilities.PageBefore {
		t.Fatalf("local thread capabilities = %+v, want pageBefore", read.Thread.Evener.Capabilities)
	}
}

func TestHubRPCTurnsListBeforeWithinAWholeSessionSnapshot(t *testing.T) {
	client, ref := realDaemonBehindHub(t, "turns-list-before-whole", 6)
	read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemLimit: 10})
	if err != nil {
		t.Fatalf("whole-session read: %v", err)
	}
	if read.OlderCursor != "" {
		t.Fatalf("whole-session read cursor = %q, want none", read.OlderCursor)
	}
	boundary := itemPosition(read.Thread.Turns, "item-04")
	if boundary == nil {
		t.Fatal("whole-session read has no positioned item-04")
	}
	page, err := client.ThreadTurnsList(t.Context(), appwire.ThreadTurnsListParams{Ref: ref, ItemLimit: 10, Before: boundary})
	if err != nil {
		t.Fatalf("cursorless turns list before item-04: %v", err)
	}
	if texts := itemTexts(page.Data); !slices.Equal(texts, []string{"item-00", "item-01", "item-02", "item-03"}) {
		t.Fatalf("cursorless turns list before item-04 = %v, want item-00..03", texts)
	}
	_, err = client.ThreadTurnsList(t.Context(), appwire.ThreadTurnsListParams{
		Ref: ref, ItemLimit: 10, Before: &appwire.ThreadItemPosition{Entry: boundary.Entry + 10_000},
	})
	assertHubStaleCursor(t, "cursorless future before", err)
}

// A client that dropped rows from the top of its window pages them back by
// naming the oldest row it kept: before rebases the cursor it holds onto that
// boundary, keeping the cursor's identity fence.
func TestHubRPCTurnsListBeforeRebasesTheCursorBoundary(t *testing.T) {
	client, ref := realDaemonBehindHub(t, "turns-list-before", 45)

	// A wide read to learn where item-30 sits, and a narrow one whose cursor
	// points before item-40: the rows between are the ones a trim dropped.
	wide, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemLimit: 40})
	if err != nil {
		t.Fatalf("wide read: %v", err)
	}
	boundary := itemPosition(wide.Thread.Turns, "item-30")
	if boundary == nil {
		t.Fatal("wide read has no positioned item-30")
	}
	narrow, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemLimit: 5})
	if err != nil {
		t.Fatalf("narrow read: %v", err)
	}
	if narrow.OlderCursor == "" {
		t.Fatal("narrow read omitted its cursor")
	}

	rebased, err := client.ThreadTurnsList(t.Context(), appwire.ThreadTurnsListParams{
		Ref: ref, ItemLimit: 5, Cursor: narrow.OlderCursor, Before: boundary,
	})
	if err != nil {
		t.Fatalf("turns list before item-30: %v", err)
	}
	if got := itemTexts(rebased.Data); !slices.Equal(got, []string{"item-25", "item-26", "item-27", "item-28", "item-29"}) {
		t.Fatalf("turns list before item-30 = %v, want item-25..29", got)
	}
	if rebased.NextCursor == "" {
		t.Fatal("turns list before item-30 ended paging with older items left")
	}

	// Without before, the cursor pages from its own boundary, as it always did.
	plain, err := client.ThreadTurnsList(t.Context(), appwire.ThreadTurnsListParams{
		Ref: ref, ItemLimit: 5, Cursor: narrow.OlderCursor,
	})
	if err != nil {
		t.Fatalf("turns list without before: %v", err)
	}
	if got := itemTexts(plain.Data); !slices.Equal(got, []string{"item-35", "item-36", "item-37", "item-38", "item-39"}) {
		t.Fatalf("turns list without before = %v, want item-35..39", got)
	}

	// The phone's case: a cursor from an early read, and before at the
	// oldest row it kept, newer than the cursor's own boundary.
	newer := itemPosition(wide.Thread.Turns, "item-40")
	if newer == nil || wide.OlderCursor == "" {
		t.Fatal("wide read has no positioned item-40 or no cursor")
	}
	forward, err := client.ThreadTurnsList(t.Context(), appwire.ThreadTurnsListParams{
		Ref: ref, ItemLimit: 5, Cursor: wide.OlderCursor, Before: newer,
	})
	if err != nil {
		t.Fatalf("turns list before item-40 from an older cursor: %v", err)
	}
	if got := itemTexts(forward.Data); !slices.Equal(got, []string{"item-35", "item-36", "item-37", "item-38", "item-39"}) {
		t.Fatalf("turns list before item-40 from an older cursor = %v, want item-35..39", got)
	}

	// No cursor at all, as when the phone's first read held the whole session:
	// the source mints one from the thread's current identity.
	cursorless, err := client.ThreadTurnsList(t.Context(), appwire.ThreadTurnsListParams{
		Ref: ref, ItemLimit: 5, Before: boundary,
	})
	if err != nil {
		t.Fatalf("cursorless turns list before item-30: %v", err)
	}
	if got := itemTexts(cursorless.Data); !slices.Equal(got, []string{"item-25", "item-26", "item-27", "item-28", "item-29"}) {
		t.Fatalf("cursorless turns list before item-30 = %v, want item-25..29", got)
	}

	// A malformed cursor, a cursor fenced to another thread, and a boundary
	// past the end of the transcript are each stale.
	otherThread, err := appitempaging.EncodeCursor(appitempaging.CursorIdentity{
		ThreadRef: "local:another-session", Incarnation: "inc-1", ProjectionVersion: appitempaging.TranscriptItemProjectionVersion,
	}, *boundary)
	if err != nil {
		t.Fatal(err)
	}
	future := &appwire.ThreadItemPosition{Entry: boundary.Entry + 10_000}
	for name, params := range map[string]appwire.ThreadTurnsListParams{
		"malformed cursor":       {Ref: ref, ItemLimit: 5, Cursor: "not-a-cursor", Before: boundary},
		"another thread's fence": {Ref: ref, ItemLimit: 5, Cursor: otherThread, Before: boundary},
		"future before":          {Ref: ref, ItemLimit: 5, Before: future},
		"future before, cursor":  {Ref: ref, ItemLimit: 5, Cursor: narrow.OlderCursor, Before: future},
	} {
		_, err := client.ThreadTurnsList(t.Context(), params)
		assertHubStaleCursor(t, name, err)
	}
}

// Nothing precedes the transcript's first item: a cursorless before there is
// an empty, exhausted page, as the daemon and a saved transcript answer, never
// a stale cursor (which tells a client to re-read, forever).
func TestHubRPCTurnsListCursorlessBeforeTheFirstItemIsEmpty(t *testing.T) {
	client, ref := realDaemonBehindHub(t, "turns-list-before-first", 45)
	wide, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemLimit: 40})
	if err != nil {
		t.Fatalf("wide read: %v", err)
	}
	fifth := itemPosition(wide.Thread.Turns, "item-05")
	if fifth == nil {
		t.Fatal("wide read has no positioned item-05")
	}
	head, err := client.ThreadTurnsList(t.Context(), appwire.ThreadTurnsListParams{Ref: ref, ItemLimit: 5, Before: fifth})
	if err != nil {
		t.Fatalf("page before item-05: %v", err)
	}
	first := itemPosition(head.Data, "item-00")
	if first == nil {
		t.Fatalf("page before item-05 = %v, want item-00 in it", itemTexts(head.Data))
	}
	page, err := client.ThreadTurnsList(t.Context(), appwire.ThreadTurnsListParams{Ref: ref, ItemLimit: 5, Before: first})
	if err != nil {
		t.Fatalf("page before the first item: %v", err)
	}
	if got := itemTexts(page.Data); len(got) != 0 || page.NextCursor != "" {
		t.Fatalf("page before the first item = %v (next %q), want empty and exhausted", got, page.NextCursor)
	}
}
