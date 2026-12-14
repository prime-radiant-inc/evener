package hub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appitempaging"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/transcriptindex"
	"primeradiant.com/evener/llm"
)

// seedIndexedPastSession saves a daemonless session whose transcript holds
// entries, and returns the hub config that finds it and the transcript path.
func seedIndexedPastSession(t *testing.T, entries ...schema.Turn) (hubcore.WebConfig, hubcore.PastEntry, string) {
	t.Helper()
	return seedIndexedPastSessionWithSystemPrompt(t, "", entries...)
}

// seedPastJournal writes one daemonless session's metadata and transcript,
// then builds the index sidecar the hub's read path answers from. The
// transcript header takes its identity from meta, so a read and the journal it
// serves agree on which session this is.
func seedPastJournal(t *testing.T, stateDir, sessionID, systemPrompt string, meta schema.SessionMeta, entries ...schema.Turn) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(stateDir, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	meta.ID = sessionID
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
	writer, err := transcript.NewWriter(filepath.Join(stateDir, "sessions", sessionID+".transcript.jsonl"), transcript.Header{
		SessionID: sessionID, CreatedAt: meta.CreatedAt, ProfileID: meta.ProfileID, Model: meta.Model, SystemPrompt: systemPrompt,
	})
	if err != nil {
		t.Fatal(err)
	}
	writer.SyncInterval = time.Hour
	for _, entry := range entries {
		if _, err := writer.Record(entry, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	indexPastTranscriptForTest(t, stateDir, sessionID)
}

// seedIndexedPastSessionWithSystemPrompt is seedIndexedPastSession with a
// system prompt in the transcript header, so a read can exercise the
// header-derived prelude turn.
func seedIndexedPastSessionWithSystemPrompt(t *testing.T, systemPrompt string, entries ...schema.Turn) (hubcore.WebConfig, hubcore.PastEntry, string) {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-indexed-0000000000")
	sessionID := "02wMz5Txv5aIxgf9yVdd0N"
	now := time.Unix(1700000000, 0).UTC()
	seedPastJournal(t, stateDir, sessionID, systemPrompt, schema.SessionMeta{
		ProfileID: "openai", Model: "gpt-5",
		EnvInfo: schema.EnvironmentInfo{WorkingDir: t.TempDir()}, CreatedAt: now, UpdatedAt: now,
	}, entries...)
	path := filepath.Join(stateDir, "sessions", sessionID+".transcript.jsonl")
	// These tests read the session's data directly rather than through the
	// hub's rebuilding state, so a sidecar that silently did not build fails
	// here rather than confusing them later.
	if _, err := os.Stat(filepath.Join(transcriptindex.DirFor(path), "CURRENT")); err != nil {
		t.Fatal("seeded session's sidecar did not build")
	}
	index := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	entry, ok := index.Find(sessionID)
	if !ok {
		t.Fatal("seeded past session not found")
	}
	return hubcore.WebConfig{Past: index}, entry, path
}

// appendTranscriptEntries appends entries to a closed transcript, as the
// session's process would while the hub is not watching.
func appendTranscriptEntries(t *testing.T, path string, entries ...schema.Turn) {
	t.Helper()
	writer, err := transcript.OpenWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if _, err := writer.Record(entry, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
}

// execution stamps entry as part of the new-format execution turn turnID.
func execution(turnID string, entry schema.Turn) schema.Turn {
	entry.Format = schema.TurnFormatIdentity
	entry.TurnID = turnID
	entry.TurnKind = schema.TurnSpanExecution
	return entry
}

func completedExecution(turnID string) schema.Turn {
	entry := schema.Turn{Kind: schema.TurnCompletion, Message: llm.Message{Role: llm.RoleUser}}
	entry.Completion = &schema.TurnCompletionInfo{Status: schema.TurnCompleted, CompletedAt: time.Unix(1700000100, 0).UTC(), DurationMS: 100}
	entry.Format = schema.TurnFormatIdentity
	entry.TurnID = turnID
	return entry
}

func toolCallEntry(turnID, callID, name, args string) schema.Turn {
	return execution(turnID, schema.Turn{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
		Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: callID, Name: name, Arguments: json.RawMessage(args)},
	}}}})
}

func toolResultsEntry(turnID, callID, name, content string) schema.Turn {
	return execution(turnID, schema.Turn{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{
		Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: callID, Name: name, Content: content},
	}}}})
}

func dispatchDaemonlessThreadRead(t *testing.T, cfg hubcore.WebConfig, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	t.Helper()
	server := newHubAppServer(cfg, appsource.NewRegistry())
	return dispatchAppwire[appwire.ThreadReadResponse](context.Background(), t, server.Router(), appwire.MethodThreadRead, mustPagingJSON(t, params))
}

func indexLatestWindow(t *testing.T, path string, limit int) transcriptindex.Window {
	t.Helper()
	index, err := transcriptindex.Open(path, transcriptindex.DirFor(path))
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	window, err := index.Latest(limit)
	if err != nil {
		t.Fatal(err)
	}
	return window
}

func TestDaemonlessThreadReadIsTheIndexLatestWindow(t *testing.T) {
	cfg, entry, path := seedIndexedPastSession(t,
		execution("turn_m1", schema.NewTurn(schema.TurnUserInput, llm.User("first question"))),
		execution("turn_m1", schema.NewTurn(schema.TurnAssistant, llm.Assistant("first answer"))),
		completedExecution("turn_m1"),
		execution("turn_m2", schema.NewTurn(schema.TurnUserInput, llm.User("second question"))),
		execution("turn_m2", schema.NewTurn(schema.TurnAssistant, llm.Assistant("second answer"))),
		completedExecution("turn_m2"),
	)
	response, err := dispatchDaemonlessThreadRead(t, cfg, appwire.ThreadReadParams{
		Ref: "local:" + entry.Row().ID, IncludeTurns: true, ItemLimit: 3, RequestGeneration: 7,
	})
	if err != nil {
		t.Fatalf("daemonless thread/read: %v", err)
	}
	window := indexLatestWindow(t, path, 3)
	var got []string
	for _, turn := range response.Thread.Turns {
		for _, item := range turn.Items {
			got = append(got, item.TranscriptKey)
		}
	}
	var want []string
	for _, candidate := range window.Candidates {
		want = append(want, candidate.Item.TranscriptKey)
	}
	if len(got) != 3 || !slices.Equal(got, want) {
		t.Fatalf("daemonless window keys = %v, want the index's latest window %v", got, want)
	}
	if !response.Authoritative || response.Epoch != 0 || response.BootGeneration != appwire.DaemonlessBootGeneration {
		t.Fatalf("daemonless read identity = authoritative %v epoch %d boot %q, want authoritative, epoch 0, %q",
			response.Authoritative, response.Epoch, response.BootGeneration, appwire.DaemonlessBootGeneration)
	}
	if response.Snapshot == nil || *response.Snapshot != (appwire.SnapshotIdentity{Incarnation: window.Incarnation, Length: window.Length}) {
		t.Fatalf("daemonless snapshot = %+v, want the index's {%s %d}", response.Snapshot, window.Incarnation, window.Length)
	}
	if response.LatestExecutionTurnID != window.LatestExecutionTurnID || response.LatestExecutionTurnID != "turn_m2" {
		t.Fatalf("daemonless latest execution = %q, want index cut %q (turn_m2)", response.LatestExecutionTurnID, window.LatestExecutionTurnID)
	}
	if response.RequestGeneration != 7 {
		t.Fatalf("requestGeneration = %d, want the request's 7 echoed", response.RequestGeneration)
	}
	if response.OlderCursor == "" {
		t.Fatal("a window short of the whole history carries no older cursor")
	}
	older, found, err := pastThreadTurnsList(context.Background(), cfg, appwire.ThreadTurnsListParams{Ref: "local:" + entry.Row().ID, Cursor: response.OlderCursor, ItemLimit: 10})
	if err != nil || !found {
		t.Fatalf("daemonless backfill = (%v, %v)", found, err)
	}
	if !older.Authoritative || older.BootGeneration != appwire.DaemonlessBootGeneration || older.Snapshot == nil || *older.Snapshot != *response.Snapshot {
		t.Fatalf("daemonless backfill identity = %+v, want authoritative, daemonless, snapshot %+v", older, *response.Snapshot)
	}
	if items := flattenTestItems(older.Data); len(items) != 1 || items[0].Text != "first question" {
		t.Fatalf("daemonless backfill items = %+v, want the one item before the window", items)
	}
}

func TestDaemonlessThreadReadHonorsTurnWindows(t *testing.T) {
	cfg, entry, _ := seedIndexedPastSession(t,
		execution("turn_m1", schema.NewTurn(schema.TurnUserInput, llm.User("first question"))),
		execution("turn_m1", schema.NewTurn(schema.TurnAssistant, llm.Assistant("first answer"))),
		completedExecution("turn_m1"),
		execution("turn_m2", schema.NewTurn(schema.TurnUserInput, llm.User("second question"))),
		execution("turn_m2", schema.NewTurn(schema.TurnAssistant, llm.Assistant("second answer"))),
		completedExecution("turn_m2"),
		execution("turn_m3", schema.NewTurn(schema.TurnUserInput, llm.User("third question"))),
		execution("turn_m3", schema.NewTurn(schema.TurnAssistant, llm.Assistant("third answer"))),
		completedExecution("turn_m3"),
	)
	for _, tc := range []struct {
		name   string
		window appwire.ThreadTurnWindow
		want   []string
	}{
		{name: "latest", window: appwire.ThreadTurnWindow{Latest: 2}, want: []string{"turn_m2", "turn_m3"}},
		{name: "exact", window: appwire.ThreadTurnWindow{Turn: "turn_m2"}, want: []string{"turn_m2"}},
		{name: "since", window: appwire.ThreadTurnWindow{Since: "turn_m1", Limit: 1}, want: []string{"turn_m2"}},
		{name: "before", window: appwire.ThreadTurnWindow{Before: &appwire.ThreadTurnBoundary{TurnID: "turn_m3", Limit: 1}}, want: []string{"turn_m2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response, err := dispatchDaemonlessThreadRead(t, cfg, appwire.ThreadReadParams{
				Ref: "local:" + entry.Row().ID, IncludeTurns: true,
				TurnWindow: &tc.window, ItemTypes: []string{"messages"},
			})
			if err != nil {
				t.Fatalf("daemonless windowed read: %v", err)
			}
			got := make([]string, 0, len(response.Thread.Turns))
			for _, turn := range response.Thread.Turns {
				got = append(got, turn.ID)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("turn ids = %v, want %v", got, tc.want)
			}
			for _, turn := range response.Thread.Turns {
				for _, item := range turn.Items {
					if item.Type != "agentMessage" && item.Type != "userMessage" && (item.Type != "steering" || item.Source != "user") {
						t.Fatalf("windowed message read returned %q item", item.Type)
					}
				}
			}
			if response.Window == nil || response.Window.AppliedBy != "saved-index" {
				t.Fatalf("window result = %+v, want saved-index", response.Window)
			}
		})
	}

	_, err := dispatchDaemonlessThreadRead(t, cfg, appwire.ThreadReadParams{
		Ref: "local:" + entry.Row().ID, IncludeTurns: true,
		TurnWindow: &appwire.ThreadTurnWindow{Turn: "missing"},
	})
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInvalidParams {
		t.Fatalf("missing saved turn error = %v, want typed invalid params", err)
	}
	data, ok := wireErr.Data.(appwire.TranscriptTurnNotFoundErrorData)
	if !ok || data.TurnID != "missing" || data.OldestTurnID != "turn_m1" || data.NewestTurnID != "turn_m3" || data.TurnCount != 3 {
		t.Fatalf("missing saved turn data = %#v", wireErr.Data)
	}
}

func TestSessionOperationsFetchesSavedItemCanonicalRanges(t *testing.T) {
	text := strings.Repeat("界", 100_000)
	cfg, entry, _ := seedIndexedPastSession(t,
		execution("turn_m1", schema.NewTurn(schema.TurnAssistant, llm.Assistant(text))),
		completedExecution("turn_m1"),
	)
	ref := "local:" + entry.Row().ID
	operations := &sessionOperations{cfg: cfg, sources: appsource.NewRegistry()}
	window, found, err := pastThreadItemReadResponseOwned(t.Context(), cfg, appwire.ThreadReadParams{
		Ref: ref, IncludeTurns: true,
		TurnWindow:   &appwire.ThreadTurnWindow{Turn: "turn_m1"},
		ItemTypes:    []string{"agentMessage"},
		MessageBytes: 64,
	}, func(options *transcriptWindowPackOptions) {
		operations.retainCanonicalWindowOptions(options)
	})
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("saved session was not found")
	}
	items := flattenTestItems(window.Thread.Turns)
	if len(items) != 1 || items[0].FetchCursor == "" {
		t.Fatalf("bounded item = %+v, want one fetchable item", items)
	}

	completeRead, err := operations.read(t.Context(), appwire.ThreadReadParams{Ref: ref, IncludeTurns: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	completeItems := flattenTestItems(completeRead.Thread.Turns)
	if len(completeItems) != 1 {
		t.Fatalf("complete saved items = %d, want 1", len(completeItems))
	}
	want, err := json.Marshal(completeItems[0])
	if err != nil {
		t.Fatal(err)
	}

	cursor := items[0].FetchCursor
	got := fetchAllItemBytes(t, operations, ref, cursor)
	if !slices.Equal(got, want) {
		t.Fatalf("fetched canonical bytes differ: got %d bytes, want %d", len(got), len(want))
	}
}

// A budget-elided system prompt must settle and be fetchable. The prelude is
// immutable, so its item carries a stable nonzero version instead of reading
// as in flight forever, which used to leave every re-read with no fetch cursor.
func TestPreludeSystemPromptElisionIsFetchable(t *testing.T) {
	prompt := strings.Repeat("system guidance ", 2_000)
	cfg, entry, _ := seedIndexedPastSessionWithSystemPrompt(t, prompt,
		execution("turn_m1", schema.NewTurn(schema.TurnAssistant, llm.Assistant("answer"))),
		completedExecution("turn_m1"),
	)
	operations := &sessionOperations{cfg: cfg, sources: newExitedLocalRegistry()}
	ref := "local:" + entry.Row().ID
	response, err := operations.turns(t.Context(), appwire.ThreadTurnsListParams{
		Ref:               ref,
		TurnWindow:        &appwire.ThreadTurnWindow{Turn: appwire.SystemPreludeTurnID},
		WindowBudgetBytes: 16 * 1024,
	})
	if err != nil {
		t.Fatalf("windowed prelude read: %v", err)
	}
	items := flattenTestItems(response.Data)
	if len(items) != 1 {
		t.Fatalf("prelude window items = %+v, want the one system prompt", items)
	}
	item := items[0]
	if item.InFlight || item.FetchCursor == "" || item.TruncatedBytes == 0 || len(item.Text) >= len(prompt) {
		t.Fatalf("elided prelude item = %+v, want a settled item with withheld bytes and a fetch cursor", item)
	}
	fetched := fetchAllItemBytes(t, operations, ref, item.FetchCursor)
	var restored appwire.ThreadItem
	if err := json.Unmarshal(fetched, &restored); err != nil {
		t.Fatalf("fetched prelude bytes are not an item: %v", err)
	}
	// PreludeTurn projects the header's system prompt after trimming space.
	if want := strings.TrimSpace(prompt); restored.Text != want {
		t.Fatalf("fetched system prompt = %d bytes, want the %d withheld bytes", len(restored.Text), len(want))
	}
}

// fetchAllItemBytes drains the FETCH pages for cursor and returns the
// reassembled canonical bytes, checking each page's offset and the Manager
// response cap.
func fetchAllItemBytes(t *testing.T, operations *sessionOperations, ref, cursor string) []byte {
	t.Helper()
	var got []byte
	for cursor != "" {
		response, err := operations.Invoke(t.Context(), appwire.ManagerView{Ref: "local:manager", Manager: true}, appwire.SessionOperationRequest{
			Fetch: &appwire.SessionFetchRequest{Ref: ref, FetchCursor: cursor},
		})
		if err != nil {
			t.Fatalf("fetch %s: %v", ref, err)
		}
		if response.Fetch == nil {
			t.Fatal("FETCH response omitted fetch payload")
		}
		encoded, err := json.Marshal(response)
		if err != nil {
			t.Fatal(err)
		}
		if len(encoded) > managerReadMaxJSONBytes {
			t.Fatalf("encoded FETCH response = %d bytes, cap %d", len(encoded), managerReadMaxJSONBytes)
		}
		fragment, err := base64.StdEncoding.DecodeString(response.Fetch.Data)
		if err != nil {
			t.Fatal(err)
		}
		if response.Fetch.Offset != uint64(len(got)) {
			t.Fatalf("range offset = %d, want %d", response.Fetch.Offset, len(got))
		}
		got = append(got, fragment...)
		cursor = response.Fetch.FetchCursor
	}
	return got
}

func TestDaemonlessThreadTurnsContinuesInsideWindowedTurn(t *testing.T) {
	entries := make([]schema.Turn, 0, 26)
	for i := range 25 {
		entries = append(entries, execution("turn_many", schema.NewTurn(schema.TurnAssistant, llm.Assistant(fmt.Sprintf("answer-%02d%s", i, strings.Repeat("x", 100))))))
	}
	entries = append(entries, completedExecution("turn_many"))
	cfg, entry, _ := seedIndexedPastSession(t, entries...)
	operations := &sessionOperations{cfg: cfg, sources: newExitedLocalRegistry()}
	ref := "local:" + entry.Row().ID
	window := appwire.ThreadWindowParams{
		TurnWindow:   &appwire.ThreadTurnWindow{Turn: "turn_many"},
		ItemTypes:    []string{"messages"},
		MessageBytes: len("answer-00"),
	}
	initial, err := operations.turns(t.Context(), appwire.ThreadTurnsListParams{
		Ref: ref, ThreadWindowParams: window,
	})
	if err != nil {
		t.Fatalf("initial daemonless window: %v", err)
	}

	got := make([]string, 0, 25)
	pageSizes := make([]int, 0, 3)
	assertRetained := func(items []appwire.ThreadItem) {
		t.Helper()
		for _, item := range items {
			cursor, _, err := appitempaging.DecodeFetchCursorForRef(item.FetchCursor, ref)
			if err != nil {
				t.Fatalf("decode saved fetch cursor: %v", err)
			}
			if _, ok := operations.canonicalItemStore().get(cursor.Token); !ok {
				t.Fatalf("saved fetch cursor for %q has no retained canonical bytes", item.Text)
			}
		}
	}
	initialItems := flattenTestItems(initial.Data)
	pageSizes = append(pageSizes, len(initialItems))
	assertRetained(initialItems)
	for _, item := range initialItems {
		got = append(got, item.Text)
	}
	if len(initial.Data) != 1 || initial.Data[0].Elision == nil {
		t.Fatalf("initial daemonless window = %+v, want one elided turn", initial.Data)
	}
	cursor := initial.Data[0].Elision.ContinuationCursor
	for cursor != "" {
		page, err := operations.turns(t.Context(), appwire.ThreadTurnsListParams{
			Ref: ref, Cursor: cursor, ThreadWindowParams: window,
		})
		if err != nil {
			t.Fatalf("daemonless continuation after %d items: %v", len(got), err)
		}
		items := flattenTestItems(page.Data)
		pageSizes = append(pageSizes, len(items))
		assertRetained(items)
		for _, item := range items {
			got = append(got, item.Text)
		}
		cursor = ""
		if len(page.Data) == 1 && page.Data[0].Elision != nil {
			cursor = page.Data[0].Elision.ContinuationCursor
		}
	}
	want := make([]string, 25)
	for i := range want {
		want[i] = fmt.Sprintf("answer-%02d", i)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("continued saved item IDs = %v, want every item once in transcript order", got)
	}
	if wantSizes := []int{10, 10, 5}; !slices.Equal(pageSizes, wantSizes) {
		t.Fatalf("saved window page sizes = %v, want omitted-limit default %v", pageSizes, wantSizes)
	}
}

func TestDaemonlessThreadTurnsServesThreadIDOnlyWindowRequest(t *testing.T) {
	cfg, entry, _ := seedIndexedPastSession(t,
		execution("turn_id_only", schema.NewTurn(schema.TurnAssistant, llm.Assistant("answer"))),
		completedExecution("turn_id_only"),
	)
	operations := &sessionOperations{cfg: cfg, sources: newExitedLocalRegistry()}
	page, err := operations.turns(t.Context(), appwire.ThreadTurnsListParams{
		ThreadID:   entry.Row().ID,
		TurnWindow: &appwire.ThreadTurnWindow{Turn: "turn_id_only"},
	})
	if err != nil {
		t.Fatalf("thread id only windowed turns list: %v", err)
	}
	items := flattenTestItems(page.Data)
	if len(items) != 1 || items[0].Text != "answer" {
		t.Fatalf("thread id only window items = %+v, want the requested turn's item", items)
	}
	if page.Window == nil {
		t.Fatal("thread id only window request served no window metadata")
	}
}

func TestDaemonlessLatestContinuationIgnoresLaterAppend(t *testing.T) {
	entries := make([]schema.Turn, 0, 6)
	for _, turnID := range []string{"turn-a", "turn-b", "turn-c"} {
		entries = append(entries,
			execution(turnID, schema.NewTurn(schema.TurnAssistant, llm.Assistant(strings.Repeat(turnID, 2_500)))),
			completedExecution(turnID),
		)
	}
	cfg, entry, path := seedIndexedPastSession(t, entries...)
	sources := newExitedLocalRegistry()
	server := appserver.NewServer(appserver.ServerConfig{})
	operations := &sessionOperations{cfg: cfg, sources: sources, server: server, relays: newHubRelay(server, cfg, sources)}
	ref := "local:" + entry.Row().ID
	params := appwire.ThreadTurnsListParams{
		Ref:               ref,
		TurnWindow:        &appwire.ThreadTurnWindow{Latest: 3},
		WindowBudgetBytes: 1,
	}

	initial, err := operations.turns(t.Context(), params)
	if err != nil {
		t.Fatal(err)
	}
	if initial.Window == nil || initial.Window.ContinuationCursor == "" {
		t.Fatalf("initial saved latest window = %+v, want a continuation", initial)
	}
	appendTranscriptEntries(t, path,
		execution("turn-d", schema.NewTurn(schema.TurnAssistant, llm.Assistant(strings.Repeat("turn-d", 2_500)))),
		completedExecution("turn-d"),
	)

	got := turnIDsFromTurns(initial.Data)
	cursor := initial.Window.ContinuationCursor
	for range 10 {
		if cursor == "" {
			break
		}
		continuedParams := params
		continuedParams.Cursor = cursor
		page, err := operations.turns(t.Context(), continuedParams)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, turnIDsFromTurns(page.Data)...)
		cursor = ""
		if page.Window != nil {
			cursor = page.Window.ContinuationCursor
		}
	}
	if cursor != "" {
		t.Fatal("saved latest continuation did not terminate")
	}
	if want := []string{"turn-c", "turn-b", "turn-a"}; !slices.Equal(got, want) {
		t.Fatalf("saved latest continuation turns = %v, want original selection %v", got, want)
	}
}

func TestSessionOperationsContinuesAcrossEmptyBoundarySaved(t *testing.T) {
	checkpoint := schema.Turn{
		Format: schema.TurnFormatIdentity, TurnID: "turn-b", TurnKind: schema.TurnSpanExecution, Kind: schema.TurnCheckpoint,
	}
	cfg, entry, _ := seedIndexedPastSession(t,
		execution("turn-a", schema.NewTurn(schema.TurnAssistant, llm.Assistant(strings.Repeat("a", 9_000)))),
		completedExecution("turn-a"),
		checkpoint,
		execution("turn-c", schema.NewTurn(schema.TurnAssistant, llm.Assistant(strings.Repeat("c", 9_000)))),
		completedExecution("turn-c"),
	)
	sources := newExitedLocalRegistry()
	server := appserver.NewServer(appserver.ServerConfig{})
	operations := &sessionOperations{cfg: cfg, sources: sources, server: server, relays: newHubRelay(server, cfg, sources)}
	params := appwire.ThreadTurnsListParams{
		Ref:               "local:" + entry.Row().ID,
		TurnWindow:        &appwire.ThreadTurnWindow{Latest: 3},
		WindowBudgetBytes: 1,
	}
	initial, err := operations.turns(t.Context(), params)
	if err != nil {
		t.Fatal(err)
	}
	if initial.Window == nil || initial.Window.ContinuationCursor == "" {
		t.Fatalf("initial saved empty-boundary window = %+v, want a continuation", initial)
	}
	if got := turnIDsFromTurns(initial.Data); !slices.Equal(got, []string{"turn-b", "turn-c"}) {
		t.Fatalf("initial saved empty-boundary turns = %v, want [turn-b turn-c]", got)
	}
	cursor, _, direction, err := appitempaging.DecodeWindowCursorForRef(initial.Window.ContinuationCursor, params.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if direction != appitempaging.WindowCursorDirectionBackward || cursor.ResumeWindow == nil || cursor.ResumeWindow.Before == nil || cursor.ResumeWindow.Before.TurnID != "turn-b" || cursor.AnchorTurnID != "turn-c" {
		t.Fatalf("saved empty-boundary cursor = direction %q proof %+v, want backward before turn-b anchored in turn-c", direction, cursor)
	}

	params.Cursor = initial.Window.ContinuationCursor
	continued, err := operations.turns(t.Context(), params)
	if err != nil {
		t.Fatal(err)
	}
	if got := turnIDsFromTurns(continued.Data); !slices.Equal(got, []string{"turn-a"}) {
		t.Fatalf("continued saved empty-boundary turns = %v, want [turn-a]", got)
	}
}

// TestDaemonlessClientHoldingPageWhenToolResultsLands is the spec's daemonless
// held-page boundary test: a client read the page holding a tool call before
// its TOOL_RESULTS was recorded, and a later latest-window read whose window no
// longer covers the call still brings the completed call back, through the
// index's update log.
func TestDaemonlessClientHoldingPageWhenToolResultsLands(t *testing.T) {
	cfg, entry, path := seedIndexedPastSession(t,
		execution("turn_m1", schema.NewTurn(schema.TurnUserInput, llm.User("list it"))),
		toolCallEntry("turn_m1", "call_ls", "shell", `{"cmd":"ls"}`),
	)
	ref := "local:" + entry.Row().ID
	held, err := dispatchDaemonlessThreadRead(t, cfg, appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemLimit: 10, RequestGeneration: 1})
	if err != nil {
		t.Fatalf("first read: %v", err)
	}
	if held.Snapshot == nil {
		t.Fatal("first read carries no snapshot")
	}
	appendTranscriptEntries(t, path,
		toolResultsEntry("turn_m1", "call_ls", "shell", "a.txt"),
		execution("turn_m1", schema.NewTurn(schema.TurnAssistant, llm.Assistant("one file"))),
		completedExecution("turn_m1"),
	)

	later, err := dispatchDaemonlessThreadRead(t, cfg, appwire.ThreadReadParams{
		Ref: ref, IncludeTurns: true, ItemLimit: 1, RequestGeneration: 2, HeldSnapshot: held.Snapshot,
	})
	if err != nil {
		t.Fatalf("later read: %v", err)
	}
	if items := flattenTestItems(later.Thread.Turns); len(items) != 1 || items[0].Text != "one file" {
		t.Fatalf("later window = %+v, want only the final answer", items)
	}
	if later.Changes == nil {
		t.Fatal("a read holding the earlier snapshot got no changes")
	}
	var call *appwire.ThreadItem
	for i, item := range later.Changes.Items {
		if item.CallID == "call_ls" {
			call = &later.Changes.Items[i]
		}
		if item.Text == "one file" {
			t.Fatalf("changes repeat the window's item %+v", item)
		}
	}
	if call == nil || call.Status != appwire.TurnStatusCompleted || call.Output != "a.txt" {
		t.Fatalf("changes items = %+v, want the completed call_ls", later.Changes.Items)
	}
	for _, turn := range later.Changes.Turns {
		if turn.ID == "turn_m1" {
			t.Fatalf("changes repeat the window's turn %+v", turn)
		}
	}

	// A held snapshot the index can answer for gets changes even when nothing
	// changed: present and empty is a merge, absent is a full replacement.
	unchanged, err := dispatchDaemonlessThreadRead(t, cfg, appwire.ThreadReadParams{
		Ref: ref, IncludeTurns: true, ItemLimit: 1, RequestGeneration: 3, HeldSnapshot: later.Snapshot,
	})
	if err != nil {
		t.Fatalf("read holding the current snapshot: %v", err)
	}
	if unchanged.Changes == nil || len(unchanged.Changes.Items) != 0 || len(unchanged.Changes.Turns) != 0 {
		t.Fatalf("read holding the current snapshot got changes %+v, want present and empty", unchanged.Changes)
	}

	// A held snapshot of another incarnation gets a full replacement, no deltas.
	other := appwire.SnapshotIdentity{Incarnation: "another-incarnation", Length: held.Snapshot.Length}
	replaced, err := dispatchDaemonlessThreadRead(t, cfg, appwire.ThreadReadParams{
		Ref: ref, IncludeTurns: true, ItemLimit: 1, RequestGeneration: 4, HeldSnapshot: &other,
	})
	if err != nil {
		t.Fatalf("read holding another incarnation: %v", err)
	}
	if replaced.Changes != nil {
		t.Fatalf("read holding another incarnation got changes %+v, want none", replaced.Changes)
	}
}

// TestDaemonlessClientHoldingBelowFloorSnapshotGetsCursorStale pins the
// below-floor decision from the spec's phase 4 follow-ups: a held snapshot
// naming the current incarnation but predating the kept update log cannot be
// answered with the window alone (held items outside it may have changed
// with no way to tell), so the hub answers TranscriptItemCursorStale instead
// of silently merging a bare window.
func TestDaemonlessClientHoldingBelowFloorSnapshotGetsCursorStale(t *testing.T) {
	restore := transcriptindex.SetUpdateLogRecordsForTest(1)
	defer restore()
	cfg, entry, path := seedIndexedPastSession(t,
		execution("turn_m1", schema.NewTurn(schema.TurnUserInput, llm.User("first question"))),
		execution("turn_m1", schema.NewTurn(schema.TurnAssistant, llm.Assistant("first answer"))),
		completedExecution("turn_m1"),
	)
	ref := "local:" + entry.Row().ID
	held, err := dispatchDaemonlessThreadRead(t, cfg, appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemLimit: 10, RequestGeneration: 1})
	if err != nil {
		t.Fatalf("first read: %v", err)
	}
	if held.Snapshot == nil {
		t.Fatal("first read carries no snapshot")
	}

	// Push the update log's kept window past the held snapshot's length: with
	// the log capped to 1 record, a second turn's entries cut the log back
	// past held's length.
	appendTranscriptEntries(t, path,
		execution("turn_m2", schema.NewTurn(schema.TurnUserInput, llm.User("second question"))),
		execution("turn_m2", schema.NewTurn(schema.TurnAssistant, llm.Assistant("second answer"))),
		completedExecution("turn_m2"),
	)

	_, err = dispatchDaemonlessThreadRead(t, cfg, appwire.ThreadReadParams{
		Ref: ref, IncludeTurns: true, ItemLimit: 10, RequestGeneration: 2, HeldSnapshot: held.Snapshot,
	})
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) {
		t.Fatalf("below-floor read err = %v, want a WireError", err)
	}
	data, ok := wireErr.Data.(appwire.HistoryReadErrorData)
	if !ok || data.EvenerErrorInfo != appwire.ErrorTranscriptItemCursorStale {
		t.Fatalf("below-floor read error data = %#v, want transcriptItemCursorStale", wireErr.Data)
	}
}

// TestDaemonlessOpenExecutionReadsInProgressWithNoRunningTurn pins the read of
// a turn whose daemon died mid-execution: the turn has no completion, so it is
// still inProgress, but nothing runs it, so the thread names no running turn.
func TestDaemonlessOpenExecutionReadsInProgressWithNoRunningTurn(t *testing.T) {
	cfg, entry, _ := seedIndexedPastSession(t,
		execution("turn_m1", schema.NewTurn(schema.TurnUserInput, llm.User("start"))),
		execution("turn_m1", schema.NewTurn(schema.TurnAssistant, llm.Assistant("working on it"))),
	)
	response, err := dispatchDaemonlessThreadRead(t, cfg, appwire.ThreadReadParams{Ref: "local:" + entry.Row().ID, IncludeTurns: true})
	if err != nil {
		t.Fatalf("daemonless thread/read: %v", err)
	}
	if len(response.Thread.Turns) != 1 || response.Thread.Turns[0].Status != appwire.TurnStatusInProgress {
		t.Fatalf("turns = %+v, want the one open turn inProgress", response.Thread.Turns)
	}
	if response.Thread.Evener.ActiveTurnID != "" || response.Thread.Status.Type == appwire.ThreadStatusActive {
		t.Fatalf("thread status = %+v activeTurnId %q, want no running turn", response.Thread.Status, response.Thread.Evener.ActiveTurnID)
	}
}

func TestDaemonlessReadErrorCarriesTheDaemonlessGenerationAndNoSnapshot(t *testing.T) {
	cfg, entry, path := seedIndexedPastSession(t, execution("turn_m1", schema.NewTurn(schema.TurnUserInput, llm.User("start"))))
	if err := os.WriteFile(path, []byte(`{"kind":"header","format_version":1}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := dispatchDaemonlessThreadRead(t, cfg, appwire.ThreadReadParams{Ref: "local:" + entry.Row().ID, IncludeTurns: true})
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok {
		t.Fatalf("daemonless read error = %T %v, want a WireError", err, err)
	}
	data, ok := wire.Data.(appwire.HistoryReadErrorData)
	if !ok || data.BootGeneration != appwire.DaemonlessBootGeneration || data.Epoch == nil || *data.Epoch != 0 {
		t.Fatalf("daemonless read error data = %#v, want the daemonless generation and epoch 0", wire.Data)
	}
}

func TestEnrichOutputImageNotificationCompletesHistoryAndOverlayItems(t *testing.T) {
	cwd := t.TempDir()
	png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 'p', 'a', 'y'}
	if err := os.WriteFile(filepath.Join(cwd, "plot.png"), png, 0o644); err != nil {
		t.Fatal(err)
	}
	sessionID := "01HISTORYIMG"
	write := appwire.ThreadItem{
		Type: "commandExecution", ID: "item_write", ToolName: "write_file", CallID: "call_write",
		ArgumentsJSON: `{"file_path":"plot.png"}`, Output: "wrote", Status: appwire.TurnStatusCompleted,
	}
	wantURL := "/doc/image?session=" + sessionID + "&path=plot.png"

	history := enrichOutputImageNotification(sessionID, cwd, map[string]string{}, *appwire.NotificationMessage(appwire.NotifyHistoryUpdated, appwire.HistoryUpdatedParams{
		ThreadID: sessionID, Items: []appwire.ThreadItem{{Type: "agentMessage", ID: "item_text", Text: "hi"}, write},
	}).Notification)
	var updated appwire.HistoryUpdatedParams
	if err := json.Unmarshal(history.Params, &updated); err != nil {
		t.Fatal(err)
	}
	if imgs := updated.Items[1].OutputImages; len(imgs) != 1 || imgs[0].URL != wantURL {
		t.Fatalf("history/updated write_file images = %+v, want the file-backed %s", imgs, wantURL)
	}
	if updated.Items[0].Text != "hi" {
		t.Fatalf("history/updated other item = %+v, want it untouched", updated.Items[0])
	}

	overlay := enrichOutputImageNotification(sessionID, cwd, map[string]string{}, *appwire.NotificationMessage(appwire.NotifyOverlayUpserted, appwire.OverlayUpsertedParams{
		ThreadID: sessionID, Item: appwire.OverlayItem{Key: "tool:k", Kind: appwire.OverlayTool, Item: write},
	}).Notification)
	var upserted appwire.OverlayUpsertedParams
	if err := json.Unmarshal(overlay.Params, &upserted); err != nil {
		t.Fatal(err)
	}
	if imgs := upserted.Item.Item.OutputImages; len(imgs) != 1 || imgs[0].URL != wantURL {
		t.Fatalf("overlay/upserted write_file images = %+v, want the file-backed %s", imgs, wantURL)
	}
	if upserted.Item.Key != "tool:k" || upserted.Item.Kind != appwire.OverlayTool {
		t.Fatalf("overlay/upserted envelope = %+v, want it kept", upserted.Item)
	}
}

// TestDaemonlessSubagentPreviewReadsTheIndexNotTheWholeTranscript pins the
// preview of a finished subagent: its newest items come from the index's
// latest window, never from projecting the whole saved transcript.
func TestDaemonlessSubagentPreviewReadsTheIndexNotTheWholeTranscript(t *testing.T) {
	cfg, entry, _ := seedIndexedPastSession(t,
		execution("turn_m1", schema.NewTurn(schema.TurnUserInput, llm.User("one"))),
		execution("turn_m1", schema.NewTurn(schema.TurnAssistant, llm.Assistant("two"))),
		completedExecution("turn_m1"),
		execution("turn_m2", schema.NewTurn(schema.TurnUserInput, llm.User("three"))),
		execution("turn_m2", schema.NewTurn(schema.TurnAssistant, llm.Assistant("four"))),
		completedExecution("turn_m2"),
	)
	forbidWholeTranscriptProjection(t)

	server := newHubAppServer(cfg, appsource.NewRegistry())
	value, err := server.Router().Dispatch(context.Background(), appwire.Request{
		ID: appwire.NewIntID(1), Method: appwire.MethodEvenerSubagentPreview,
		Params: mustPagingJSON(t, appwire.EvenerSubagentPreviewParams{Ref: "local:" + entry.Row().ID, Limit: 2}),
	})
	if err != nil {
		t.Fatalf("subagent preview: %v", err)
	}
	preview, ok := value.(appwire.EvenerSubagentPreviewResponse)
	if !ok {
		t.Fatalf("subagent preview response = %T", value)
	}
	if len(preview.Items) != 2 || preview.Items[0].Text != "three" || preview.Items[1].Text != "four" || !preview.Truncated {
		t.Fatalf("preview = %+v, want the newest two items, truncated", preview)
	}
}

// TestDaemonlessReadRoutesAPastedImage pins a pasted image on a daemonless
// read: the item carries the sha route this hub serves the image's bytes on.
func TestDaemonlessReadRoutesAPastedImage(t *testing.T) {
	png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 'p', 'a', 's', 't', 'e'}
	cfg, entry, _ := seedIndexedPastSession(t,
		execution("turn_m1", schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: "look at this"},
			{Kind: llm.ContentImage, Image: &llm.ImageData{Data: png, MediaType: "image/png"}},
		}})),
	)
	response, err := dispatchDaemonlessThreadRead(t, cfg, appwire.ThreadReadParams{Ref: "local:" + entry.Row().ID, IncludeTurns: true})
	if err != nil {
		t.Fatalf("daemonless thread/read: %v", err)
	}
	items := flattenTestItems(response.Thread.Turns)
	want := "/s/" + entry.Row().ID + "/images/" + imageSha(png)
	if len(items) != 1 || len(items[0].Images) != 1 || items[0].Images[0].URL != want {
		t.Fatalf("items = %+v, want the pasted image routed at %s", items, want)
	}
}

func TestLiveReadEmptyCheck(t *testing.T) {
	for _, tc := range []struct {
		name  string
		turns []appwire.Turn
		empty bool
	}{
		{name: "no turns", empty: true},
		{name: "empty shells", turns: []appwire.Turn{{ID: "turn_1"}, {ID: " "}}, empty: true},
		{name: "missing turn ID", turns: []appwire.Turn{{ID: "turn_1"}, {}}},
		{name: "positioned item", turns: []appwire.Turn{{ID: "turn_1"}, {
			ID: "turn_2",
			Items: []appwire.ThreadItem{{
				ID: "item_1", Type: "agentMessage", TranscriptKey: "key_1",
				Position: &appwire.ThreadItemPosition{Entry: 1},
			}},
		}}},
		{name: "unpositioned item", turns: []appwire.Turn{{ID: "turn_1", Items: []appwire.ThreadItem{{ID: "item_1"}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var empty bool
			allocs := testing.AllocsPerRun(100, func() {
				empty = liveTurnsEmpty(tc.turns)
			})
			if empty != tc.empty {
				t.Errorf("live turns empty = %t, want %t", empty, tc.empty)
			}
			if allocs != 0 {
				t.Errorf("live empty check allocs/run = %g, want 0", allocs)
			}
		})
	}
}

// TestLiveReadWithNoItemsFallsBackUnderTheDaemonIdentity pins the live-empty
// fallback: a daemon serving the thread answers a read with no items, and
// the hub fills the window from the transcript. The daemon still streams the
// thread, so the response carries its generation and epoch and is not
// authoritative; stamping it daemonless would make the next live update
// replace the whole history again.
func TestLiveReadWithNoItemsFallsBackUnderTheDaemonIdentity(t *testing.T) {
	cfg, entry, _ := seedIndexedPastSession(t,
		execution("turn_m1", schema.NewTurn(schema.TurnUserInput, llm.User("hello"))),
		execution("turn_m1", schema.NewTurn(schema.TurnAssistant, llm.Assistant("hi"))),
	)
	ref := "local:" + entry.Row().ID
	source := &localItemPackingRPCSource{itemPackingRPCSource{
		read: appwire.ThreadReadResponse{
			Thread:         appwire.Thread{ID: entry.Row().ID, SessionID: entry.Row().ID, Source: "local", Evener: appwire.EvenerThread{Ref: ref}},
			BootGeneration: "4",
			Epoch:          2,
		},
		readCandidates: appsource.ItemCandidateResult{Exhausted: true},
	}}
	sources := appsource.NewRegistry()
	sources.Add(source)
	server := newHubAppServer(cfg, sources)
	value, err := server.Router().Dispatch(context.Background(), appwire.Request{
		ID: appwire.NewIntID(1), Method: appwire.MethodThreadRead,
		Params: mustPagingJSON(t, appwire.ThreadReadParams{Ref: ref, IncludeTurns: true}),
	})
	if err != nil {
		t.Fatalf("thread/read: %v", err)
	}
	response := value.(appwire.ThreadReadResponse)
	if len(flattenTestItems(response.Thread.Turns)) != 2 {
		t.Fatalf("turns = %+v, want the transcript's two items", response.Thread.Turns)
	}
	if response.BootGeneration != "4" || response.Epoch != 2 || response.Authoritative {
		t.Fatalf("identity = boot %q epoch %d authoritative %v, want the daemon's 4, 2, not authoritative",
			response.BootGeneration, response.Epoch, response.Authoritative)
	}
}

// TestLiveReadKeepsChangesForItemsThePackerDrops pins a source read that
// carries changes (a remote hub's daemonless read): when this hub's packer
// drops the oldest window items for size, those items reach the client in
// changes instead, so a held copy of one is not left stale.
func TestLiveReadKeepsChangesForItemsThePackerDrops(t *testing.T) {
	const ref = "codex:big"
	big := strings.Repeat("x", transcriptRPCResultSoftLimit/3)
	var items []appwire.ThreadItem
	for i := range 4 {
		position := appwire.ThreadItemPosition{Entry: uint64(i + 1)}
		items = append(items, appwire.ThreadItem{
			Type: "agentMessage", ID: fmt.Sprintf("item_%d", i), TurnID: "turn_1", Text: big,
			TranscriptKey: fmt.Sprintf("key_%d", i), Position: &position, Status: appwire.TurnStatusCompleted,
		})
	}
	turns := []appwire.Turn{{ID: "turn_1", Items: items}}
	candidates, err := appitempaging.CandidatesFromTurns(turns)
	if err != nil {
		t.Fatal(err)
	}
	source := &itemPackingRPCSource{
		read: appwire.ThreadReadResponse{
			Thread:         appwire.Thread{ID: "big", Source: "codex", Evener: appwire.EvenerThread{Ref: ref}, Turns: turns},
			BootGeneration: appwire.DaemonlessBootGeneration,
			Authoritative:  true,
			Changes:        &appwire.HistoryChanges{},
		},
		readCandidates: appsource.ItemCandidateResult{
			Candidates: appitempaging.TranscriptItemWindow{Candidates: candidates},
			Identity:   appitempaging.CursorIdentity{ThreadRef: ref, Incarnation: "remote", ProjectionVersion: 1},
			Exhausted:  true,
		},
	}
	sources := appsource.NewRegistry()
	sources.Add(source)
	server := newHubAppServer(hubcore.WebConfig{Past: hubcore.NewPastIndex("")}, sources)
	value, err := server.Router().Dispatch(context.Background(), appwire.Request{
		ID: appwire.NewIntID(1), Method: appwire.MethodThreadRead,
		Params: mustPagingJSON(t, appwire.ThreadReadParams{Ref: ref, IncludeTurns: true}),
	})
	if err != nil {
		t.Fatalf("thread/read: %v", err)
	}
	response := value.(appwire.ThreadReadResponse)
	windowKeys := map[string]bool{}
	for _, item := range flattenTestItems(response.Thread.Turns) {
		windowKeys[item.TranscriptKey] = true
	}
	if len(windowKeys) == len(items) {
		t.Fatal("the packer dropped nothing; the fixture is too small")
	}
	changed := map[string]bool{}
	if response.Changes != nil {
		for _, item := range response.Changes.Items {
			changed[item.TranscriptKey] = true
		}
	}
	for _, item := range items {
		if !windowKeys[item.TranscriptKey] && !changed[item.TranscriptKey] {
			t.Fatalf("item %s is in neither the window %v nor changes %v", item.TranscriptKey, windowKeys, changed)
		}
	}
}

// TestDeletingASessionRemovesItsTranscriptIndex pins the deletion sweep over
// the transcript index sidecar: the <transcript>.index directory goes with
// the transcript, and the hub's cached handle on it is closed rather than
// left open on a deleted file.
func TestDeletingASessionRemovesItsTranscriptIndex(t *testing.T) {
	_, entry, path := seedIndexedPastSession(t, execution("turn_m1", schema.NewTurn(schema.TurnUserInput, llm.User("hello"))))
	index, err := pastTranscriptIndexes.Acquire(path)
	if err != nil {
		t.Fatal(err)
	}
	pastTranscriptIndexes.Release(index)
	if _, err := os.Stat(transcriptindex.DirFor(path)); err != nil {
		t.Fatalf("the read left no sidecar: %v", err)
	}

	if err := (&WebServer{}).removeProjectDeletionArtifacts(entry.StateDir, entry.Row().ID); err != nil {
		t.Fatalf("removeProjectDeletionArtifacts: %v", err)
	}
	if _, err := os.Stat(transcriptindex.DirFor(path)); !os.IsNotExist(err) {
		t.Fatalf("sidecar after deletion: %v, want it gone", err)
	}
	if _, err := index.Incarnation(); err == nil {
		t.Fatal("the hub's cached handle on the deleted transcript is still open")
	}
}

// TestEnrichOutputImageNotificationRoutesAUserImage pins a pasted image on a
// relayed history/updated: the user message carries the image's sha, and the
// relay stamps the route this hub serves its bytes on, as a read does.
func TestEnrichOutputImageNotificationRoutesAUserImage(t *testing.T) {
	sessionID := "01HISTORYIMG"
	sha := strings.Repeat("f", 64)
	enriched := enrichOutputImageNotification(sessionID, "", map[string]string{}, *appwire.NotificationMessage(appwire.NotifyHistoryUpdated, appwire.HistoryUpdatedParams{
		ThreadID: sessionID,
		Items: []appwire.ThreadItem{{
			Type: "userMessage", ID: "item_user", Text: "look",
			Images: []appwire.InputItem{{Type: "input_image", MediaType: "image/png", Metadata: map[string]string{"sha": sha, "size": "12"}}},
		}},
	}).Notification)
	var updated appwire.HistoryUpdatedParams
	if err := json.Unmarshal(enriched.Params, &updated); err != nil {
		t.Fatal(err)
	}
	if want := "/s/" + sessionID + "/images/" + sha; len(updated.Items) != 1 || len(updated.Items[0].Images) != 1 || updated.Items[0].Images[0].URL != want {
		t.Fatalf("items = %+v, want the user image routed at %s", updated.Items, want)
	}
}
