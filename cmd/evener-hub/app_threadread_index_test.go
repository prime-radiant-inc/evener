package hub

import (
	"bytes"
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
	"unicode"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/appitempaging"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/internal/transcriptindex"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/server"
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

// TestColdReadDerivesTotalsWithoutScan pins that the first daemonless read of a
// session with a current sidecar answers its token total and failed-tool-call
// count from the index, paying no transcript scan (#4667).
func TestColdReadDerivesTotalsWithoutScan(t *testing.T) {
	cfg, params, _ := seedLargePastThread(t, 200)

	original := pastDerivedTotalsScan
	scanCalls := 0
	pastDerivedTotalsScan = func(path string, fromEntryOrdinal int) (*appwire.EvenerUsage, int, error) {
		scanCalls++
		return original(path, fromEntryOrdinal)
	}
	defer func() { pastDerivedTotalsScan = original }()

	pastTranscriptCache = apptranscript.NewTurnCache()
	response, found, err := pastThreadReadResponse(context.Background(), cfg, params)
	if err != nil || !found {
		t.Fatalf("pastThreadReadResponse = %v, %v", err, found)
	}
	if scanCalls != 0 {
		t.Fatalf("cold read scanned the transcript %d time(s); the current sidecar should answer", scanCalls)
	}
	if response.Thread.Evener.Usage == nil || response.Thread.Evener.FailedToolCalls == nil {
		t.Fatalf("cold read did not stamp derived totals: usage=%v failures=%v",
			response.Thread.Evener.Usage, response.Thread.Evener.FailedToolCalls)
	}
}

// TestPastThreadTurnsListDoesNotDeriveIndexedTotals pins that a history page
// does not read the session's own-span totals from the index: thread/turns/list
// never returns them, so computing them per page is discarded work that grows
// with the session's history. The page's fragments must still be the indexed
// window's.
func TestPastThreadTurnsListDoesNotDeriveIndexedTotals(t *testing.T) {
	cfg, entry := seedPastItemPagingThread(t)
	ctx := context.Background()
	ref := localAppRef(entry.Row().ID)

	// Obtain the cursor from the public page before asserting on the private
	// page the turns-list path builds from it.
	latestList, found, err := pastThreadTurnsList(ctx, cfg, appwire.ThreadTurnsListParams{Ref: ref, ItemLimit: 40})
	if err != nil || !found {
		t.Fatalf("latest turns/list = (%+v, %v, %v)", latestList, found, err)
	}
	if latestList.NextCursor == "" {
		t.Fatal("latest turns/list has no older cursor")
	}

	latest, err := pastEntryPageItems(ctx, entry, appwire.ThreadTurnsListParams{Ref: ref, ItemLimit: 40}, 40)
	if err != nil {
		t.Fatalf("latest page: %v", err)
	}
	requirePageFragments(t, "latest", latest, 34, 6)
	if !latest.Candidates[0].HasEarlierItems {
		t.Fatal("latest page's first fragment does not report earlier items")
	}

	older, err := pastEntryPageItems(ctx, entry, appwire.ThreadTurnsListParams{Ref: ref, ItemLimit: 40, Cursor: latestList.NextCursor}, 40)
	if err != nil {
		t.Fatalf("older cursor page: %v", err)
	}
	requirePageFragments(t, "older cursor", older, 7)

	before, err := pastEntryPageItems(ctx, entry, appwire.ThreadTurnsListParams{Ref: ref, ItemLimit: 40, Before: &latest.Candidates[0].Position}, 40)
	if err != nil {
		t.Fatalf("before page: %v", err)
	}
	requirePageFragments(t, "before", before, 7)

	for name, page := range map[string]pastItemPage{"latest": latest, "older cursor": older, "before": before} {
		if page.Derived != nil {
			t.Fatalf("%s page computed discarded session totals", name)
		}
	}
}

// requirePageFragments fails unless page breaks into fragments with exactly the
// given item counts, in order.
func requirePageFragments(t *testing.T, name string, page pastItemPage, want ...int) {
	t.Helper()
	var got []int
	for i := 0; i < len(page.Candidates); {
		turnID := page.Candidates[i].TurnID
		count := 0
		for i < len(page.Candidates) && page.Candidates[i].TurnID == turnID {
			count++
			i++
		}
		got = append(got, count)
	}
	if len(got) != len(want) {
		t.Fatalf("%s page fragments = %v, want %v", name, got, want)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("%s page fragments = %v, want %v", name, got, want)
	}
}

// seedMidTurnDivergencePastSession saves a fork-child-shaped session whose
// DivergenceTurn cuts inside a multi-entry turn, so the index refuses to derive
// its totals and a totals reader must fall back to the transcript scan. Each
// turn's entries share a TurnID, as a new-format transcript records them.
func seedMidTurnDivergencePastSession(t *testing.T) (hubcore.WebConfig, hubcore.PastEntry) {
	t.Helper()
	parentUsage := llm.Usage{InputTokens: 9000, OutputTokens: 900, TotalTokens: 9900}
	childUsage := llm.Usage{InputTokens: 4000, OutputTokens: 400, TotalTokens: 4400}
	entries := []schema.Turn{
		execution("turn_fork_0", schema.NewTurn(schema.TurnUserInput, llm.User("inherited question"))),
		execution("turn_fork_0", schema.Turn{
			Kind: schema.TurnAssistant, Message: llm.Assistant("inherited answer"), Usage: parentUsage,
		}),
		completedExecution("turn_fork_0"),
		execution("turn_fork_1", schema.NewTurn(schema.TurnUserInput, llm.User("own question"))),
		execution("turn_fork_1", schema.Turn{
			Kind: schema.TurnAssistant,
			Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
				{Kind: llm.ContentText, Text: "own answer"},
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
					ID: "call_fork_1", Name: "shell", Arguments: json.RawMessage(`{"argv":["false"]}`),
				}},
			}},
			Usage: childUsage,
		}),
		execution("turn_fork_1", schema.Turn{
			Kind: schema.TurnToolResults,
			Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{
				Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
					ToolCallID: "call_fork_1", Name: "shell", Content: "failed", IsError: true,
				},
			}}},
		}),
		completedExecution("turn_fork_1"),
	}
	for i := range 20 {
		turnID := fmt.Sprintf("turn_fill_%02d", i)
		entries = append(entries,
			execution(turnID, schema.NewTurn(schema.TurnUserInput, llm.User("filler"))),
			execution(turnID, schema.NewTurn(schema.TurnAssistant, llm.Assistant("filler"))),
		)
	}
	// Extra completed turns keep the page over one 40-item window so the guard
	// has a real older cursor to request. They carry no usage or failures.
	cfg, entry, _ := seedIndexedPastSession(t, entries...)
	// A cut at 3 lands inside the inherited turn, whose record spans entries
	// 1-3, so the index cannot express the suffix.
	meta, err := entry.MetaFor()
	if err != nil {
		t.Fatal(err)
	}
	meta.DivergenceTurn = 3
	meta.ParentSessionID = "02wMz5Txv5aIxgf9yVdd0P"
	if err := schema.SaveSessionMeta(entry.StateDir, meta); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.Past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	entry, ok := cfg.Past.Find(entry.Row().ID)
	if !ok {
		t.Fatal("rebuilt past index did not find the fork fixture")
	}
	return cfg, entry
}

// TestPastThreadTurnsListDoesNotScanFallbackTotals pins that a history page
// whose index cannot derive session totals does not fall back to the transcript
// scan either: the page discards the figures. thread/read on the same fixture
// must still run the fallback and report the fixture's own-span totals.
//
// pastDerivedTotalsScan and pastTranscriptCache are package globals, so this
// test is serial like TestColdReadDerivesTotalsWithoutScan.
func TestPastThreadTurnsListDoesNotScanFallbackTotals(t *testing.T) {
	cfg, entry := seedMidTurnDivergencePastSession(t)
	ctx := context.Background()
	ref := localAppRef(entry.Row().ID)

	// Prove the fixture actually forces the fallback: the sidecar refuses the
	// mid-turn cut rather than answering it.
	path := pastTranscriptPath(entry)
	index, err := transcriptindex.Open(path, transcriptindex.DirFor(path))
	if err != nil {
		t.Fatalf("open fixture index: %v", err)
	}
	meta, err := entry.MetaFor()
	if err != nil {
		t.Fatal(err)
	}
	_, _, derivedErr := index.DerivedTotals(meta.DivergenceTurn)
	if closeErr := index.Close(); closeErr != nil {
		t.Fatalf("close fixture index: %v", closeErr)
	}
	if !errors.Is(derivedErr, transcriptindex.ErrDerivedTotalsUnavailable) {
		t.Fatalf("fixture index derived totals error = %v, want ErrDerivedTotalsUnavailable", derivedErr)
	}

	original := pastDerivedTotalsScan
	scanCalls := 0
	pastDerivedTotalsScan = func(path string, fromEntryOrdinal int) (*appwire.EvenerUsage, int, error) {
		scanCalls++
		return original(path, fromEntryOrdinal)
	}
	t.Cleanup(func() { pastDerivedTotalsScan = original })
	pastTranscriptCache = apptranscript.NewTurnCache()

	latest, found, err := pastThreadTurnsList(ctx, cfg, appwire.ThreadTurnsListParams{Ref: ref, ItemLimit: 40})
	if err != nil || !found {
		t.Fatalf("latest turns/list = (%+v, %v, %v)", latest, found, err)
	}
	if len(latest.Data) == 0 {
		t.Fatal("latest turns/list returned no data")
	}
	if latest.NextCursor == "" {
		t.Fatal("latest turns/list has no older cursor")
	}
	older, found, err := pastThreadTurnsList(ctx, cfg, appwire.ThreadTurnsListParams{Ref: ref, ItemLimit: 40, Cursor: latest.NextCursor})
	if err != nil || !found {
		t.Fatalf("older turns/list = (%+v, %v, %v)", older, found, err)
	}
	if len(older.Data) == 0 {
		t.Fatal("older turns/list returned no data")
	}
	if scanCalls != 0 {
		t.Fatalf("history pages scanned the transcript %d time(s) for totals they discard", scanCalls)
	}

	// The same fixture's thread/read still owes the totals, so it must scan and
	// report the child's own span.
	pastTranscriptCache = apptranscript.NewTurnCache()
	scanCalls = 0
	read, found, err := pastThreadReadResponse(ctx, cfg, appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemLimit: 40})
	if err != nil || !found {
		t.Fatalf("thread/read = (%+v, %v, %v)", read, found, err)
	}
	if scanCalls == 0 {
		t.Fatal("thread/read did not run the fallback totals scan")
	}
	wantUsage := appwire.EvenerUsage{InputTokens: 4000, OutputTokens: 400, TotalTokens: 4400}
	if read.Thread.Evener.Usage == nil || *read.Thread.Evener.Usage != wantUsage {
		t.Fatalf("thread/read usage = %+v, want the child's own span %+v", read.Thread.Evener.Usage, wantUsage)
	}
	if read.Thread.Evener.FailedToolCalls == nil || *read.Thread.Evener.FailedToolCalls != 1 {
		t.Fatalf("thread/read failed tool calls = %v, want 1", read.Thread.Evener.FailedToolCalls)
	}
}

// seedPastSessionWithUsage writes a real transcript whose assistant entries
// carry the given per-turn usage, plus a meta without CumulativeUsage, as
// writeChildWithConfig in agent/internal/conversation/branch/fork.go does.
// A positive divergenceTurn marks a fork child. Earlier entries belong to the
// inherited parent prefix. The past index sees only this session.
//
// The id is minted rather than passed in: PastIndex.Rebuild drops any session
// whose id fails identifier.ValidateSessionID (a 22-char base62 UUIDv7 payload)
// and says nothing about it, so a readable placeholder makes the seeded session
// invisible to every reader.
func seedPastSessionWithUsage(t testing.TB, divergenceTurn int, usages []llm.Usage) (hubcore.WebConfig, hubcore.PastEntry) {
	t.Helper()
	now := time.Unix(1700000000, 0).UTC()
	meta := schema.SessionMeta{
		ProfileID: "anthropic", Model: "claude-opus-4-5",
		CreatedAt: now, UpdatedAt: now, TurnCount: len(usages),
		EnvInfo:        schema.EnvironmentInfo{WorkingDir: "/tmp/project"},
		DivergenceTurn: divergenceTurn,
	}
	if divergenceTurn > 0 {
		meta.ParentSessionID = identifier.MustNewSessionID()
	}
	idx, sessionID, _ := seedPastProjectState(t, "project-usage", "", meta, func(stateDir, sessionID string) {
		w, err := transcript.NewWriter(filepath.Join(stateDir, "sessions", sessionID+".transcript.jsonl"), transcript.Header{
			SessionID: sessionID, CreatedAt: now, ProfileID: "anthropic", Model: "claude-opus-4-5",
		})
		if err != nil {
			t.Fatal(err)
		}
		// Fixture, not a durability test: batch the writes so seeding does not pay
		// one fsync per Append (same reason seedBoundedPastThread does).
		w.SyncInterval = time.Hour
		for _, u := range usages {
			// One logical turn per usage: a user input opens the turn and the
			// assistant reply (carrying the usage) continues it.
			if _, err := w.Record(schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("in")}, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
				t.Fatal(err)
			}
			if _, err := w.Record(schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant("saved turn"), Usage: u}, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		indexPastTranscriptForTest(t, stateDir, sessionID)
	})
	entry, ok := idx.Find(sessionID)
	if !ok {
		t.Fatalf("past index did not find seeded session %s", sessionID)
	}
	return hubcore.WebConfig{Past: idx, Registry: pricingRegistry(t)}, entry
}

func readSeededThread(t testing.TB, cfg hubcore.WebConfig, entry hubcore.PastEntry) appwire.Thread {
	t.Helper()
	thread, ok := requirePastThreadForRead(t, cfg, appwire.ThreadReadParams{Ref: "local:" + entry.Row().ID})
	if !ok {
		t.Fatalf("past thread %s not found", entry.Row().ID)
	}
	return thread
}

// A fork child's meta carries no CumulativeUsage. The read path sums the
// session's own span of the full transcript, independent of the client window.
func TestPastThreadRead_DerivesSessionUsageFromFullTranscriptWhenMetaHasNone(t *testing.T) {
	cfg, entry := seedPastSessionWithUsage(t, 0, []llm.Usage{
		{InputTokens: 1000, OutputTokens: 100, TotalTokens: 1100},
		{InputTokens: 2000, OutputTokens: 200, TotalTokens: 2200},
		{InputTokens: 3000, OutputTokens: 300, TotalTokens: 3300},
	})

	thread := readSeededThread(t, cfg, entry)

	if thread.Evener.Usage == nil {
		t.Fatalf("thread.Evener.Usage = nil; want the full-transcript sum, not an empty total")
	}
	want := appwire.EvenerUsage{InputTokens: 6000, OutputTokens: 600, TotalTokens: 6600}
	if got := *thread.Evener.Usage; got != want {
		t.Fatalf("thread.Evener.Usage = %+v, want %+v", got, want)
	}
	if !strings.HasPrefix(thread.Evener.Cost, "~$") {
		t.Fatalf("thread.Evener.Cost = %q, want a ~$ estimate derived from the recovered total", thread.Evener.Cost)
	}
}

// A fork's tokens are not the parent's. The child transcript OPENS with a
// verbatim copy of the parent's prefix, so summing the whole file would charge
// the child for spend it never made. Only the post-divergence span counts.
func TestPastThreadRead_ForkUsageExcludesTheInheritedParentPrefix(t *testing.T) {
	// Each usage is one logical turn of two entries (user + assistant), so
	// the parent's two usages occupy entries 1-4 and the child's own history
	// starts at entry 5.
	cfg, entry := seedPastSessionWithUsage(t, 5, []llm.Usage{
		{InputTokens: 1000, OutputTokens: 100, TotalTokens: 1100}, // parent's
		{InputTokens: 2000, OutputTokens: 200, TotalTokens: 2200}, // parent's
		{InputTokens: 4000, OutputTokens: 400, TotalTokens: 4400}, // the child's own
		{InputTokens: 5000, OutputTokens: 500, TotalTokens: 5500}, // the child's own
	})

	thread := readSeededThread(t, cfg, entry)

	if thread.Evener.Usage == nil {
		t.Fatalf("thread.Evener.Usage = nil, want the child's own post-divergence total")
	}
	want := appwire.EvenerUsage{InputTokens: 9000, OutputTokens: 900, TotalTokens: 9900}
	if got := *thread.Evener.Usage; got != want {
		t.Fatalf("thread.Evener.Usage = %+v, want %+v (the parent's 3000/300 prefix must not be counted)", got, want)
	}
}

// A meta that DOES carry CumulativeUsage is authoritative: it is the daemon's
// own running total, and re-deriving would risk a second, disagreeing figure.
// Proven with a transcript whose per-turn sum deliberately differs.
func TestPastThreadRead_PersistedCumulativeUsageWinsOverTheDerivedSum(t *testing.T) {
	cfg, entry := seedPastSessionWithUsage(t, 0, []llm.Usage{
		{InputTokens: 1000, OutputTokens: 100, TotalTokens: 1100},
	})
	meta, err := entry.MetaFor()
	if err != nil {
		t.Fatal(err)
	}
	meta.CumulativeUsage = schema.CumulativeUsage{InputTokens: 7777, OutputTokens: 777, TotalTokens: 8554}
	if err := schema.SaveSessionMeta(entry.StateDir, meta); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.Past.Rebuild(); err != nil {
		t.Fatal(err)
	}

	thread := readSeededThread(t, cfg, entry)

	if thread.Evener.Usage == nil || thread.Evener.Usage.InputTokens != 7777 {
		t.Fatalf("thread.Evener.Usage = %+v, want the persisted 7777 total, not the derived 1000", thread.Evener.Usage)
	}
}

// An aside fork holds only the inherited prefix until someone opens and runs it.
// It has spent nothing, and the honest report for "nothing measured" is an
// ABSENT total — never a zero that renders as a real "↑0 ↓0" or a "~$0.00".
func TestPastThreadRead_UnopenedForkReportsAbsentUsageNotZero(t *testing.T) {
	cfg, entry := seedPastSessionWithUsage(t, 5, []llm.Usage{
		{InputTokens: 1000, OutputTokens: 100, TotalTokens: 1100},
		{InputTokens: 2000, OutputTokens: 200, TotalTokens: 2200},
	})

	thread := readSeededThread(t, cfg, entry)

	if thread.Evener.Usage != nil {
		t.Fatalf("thread.Evener.Usage = %+v, want nil (an unopened fork has spent nothing)", thread.Evener.Usage)
	}
	if thread.Evener.Cost != "" {
		t.Fatalf("thread.Evener.Cost = %q, want \"\" (no total means no cost, never ~$0.00)", thread.Evener.Cost)
	}
}

// A legacy format_version 1 transcript must leave the total ABSENT and still
// project the rest of the thread. Reporting "unknown" is honest; guessing is
// not, and a missing token total is no reason to fail the whole read. This is
// the bulk of a real state dir: 1580 of 1592 transcripts on the author's
// machine are still v1.
func TestPastThreadRead_LegacyTranscriptLeavesUsageAbsentWithoutFailing(t *testing.T) {
	cfg, entry := seedPastSessionWithUsage(t, 0, []llm.Usage{
		{InputTokens: 1000, OutputTokens: 100, TotalTokens: 1100},
	})
	path := filepath.Join(entry.StateDir, "sessions", entry.Row().ID+".transcript.jsonl")
	if err := os.WriteFile(path, []byte(`{"kind":"header","format_version":1}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	thread := readSeededThread(t, cfg, entry)

	if thread.Evener.Usage != nil || thread.Evener.Cost != "" {
		t.Fatalf("legacy-transcript thread usage=%+v cost=%q, want both absent", thread.Evener.Usage, thread.Evener.Cost)
	}
	if thread.ID != entry.Row().ID {
		t.Fatalf("thread.ID = %q, want the rest of the projection intact", thread.ID)
	}
}

// A session whose transcript is gone (the meta survives, the file does not)
// reports absent rather than erroring the read.
func TestPastThreadRead_MissingTranscriptLeavesUsageAbsentWithoutFailing(t *testing.T) {
	cfg, entry := seedPastSessionWithUsage(t, 0, []llm.Usage{
		{InputTokens: 1000, OutputTokens: 100, TotalTokens: 1100},
	})
	if err := os.Remove(filepath.Join(entry.StateDir, "sessions", entry.Row().ID+".transcript.jsonl")); err != nil {
		t.Fatal(err)
	}

	thread := readSeededThread(t, cfg, entry)

	if thread.Evener.Usage != nil || thread.Evener.Cost != "" {
		t.Fatalf("no-transcript thread usage=%+v cost=%q, want both absent", thread.Evener.Usage, thread.Evener.Cost)
	}
}

// THE POINT of doing this server-side. The derived total covers the WHOLE
// transcript, so it must not change with the window thread/read returns. This is
// exactly the difference between the server's honest full-session figure and the
// client's "tokens (loaded turns)" fallback.
func TestPastThreadRead_DerivedUsageIsIndependentOfTheTurnWindow(t *testing.T) {
	usages := make([]llm.Usage, 60)
	for i := range usages {
		usages[i] = llm.Usage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110}
	}
	cfg, entry := seedPastSessionWithUsage(t, 0, usages)

	windowed, ok := requirePastThreadReadResponse(t, cfg, appwire.ThreadReadParams{
		Ref: "local:" + entry.Row().ID, IncludeTurns: true, ItemLimit: 10,
	})
	if !ok {
		t.Fatal("past thread not found")
	}
	if windowed.OlderCursor == "" {
		t.Fatalf("expected a truncated window (OlderCursor set) over 60 turns; got %d turns uncut", len(windowed.Thread.Turns))
	}
	if windowed.Thread.Evener.Usage == nil {
		t.Fatalf("windowed read thread.Evener.Usage = nil, want the full-transcript total")
	}
	want := appwire.EvenerUsage{InputTokens: 6000, OutputTokens: 600, TotalTokens: 6600}
	if got := *windowed.Thread.Evener.Usage; got != want {
		t.Fatalf("windowed read usage = %+v, want the full %+v (a window must not shrink the session total)", got, want)
	}
}

// The per-entry list sweep must NOT pay a transcript scan per session: on a real
// state dir that is a read of every transcript there (~1s measured over 1592).
// pastEntryThread is the sweep's projector, so it stays on the persisted field
// alone, and an absent total there is the honest cost of that bound.
func TestPastEntryThread_DoesNotDeriveUsageOnTheListSweepPath(t *testing.T) {
	cfg, entry := seedPastSessionWithUsage(t, 0, []llm.Usage{
		{InputTokens: 1000, OutputTokens: 100, TotalTokens: 1100},
	})

	thread := requirePastEntryThread(t, cfg, entry, false)

	if thread.Evener.Usage != nil {
		t.Fatalf("pastEntryThread usage = %+v, want nil; the sweep projector must not scan transcripts", thread.Evener.Usage)
	}
}

func TestSavedThreadReadExactWindowPreservesEmptyCheckpointTurn(t *testing.T) {
	const id = "02wMz5Txv5aIxgf9yVdd0P"
	root := t.TempDir()
	state := filepath.Join(root, "projects", "project-empty-checkpoint-0000000000")
	checkpoint := schema.Turn{
		Format: schema.TurnFormatIdentity, TurnID: "turn_empty", TurnKind: schema.TurnSpanExecution, Kind: schema.TurnCheckpoint,
	}
	seedPastJournal(t, state, id, "", schema.SessionMeta{}, checkpoint)
	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))

	response, ok, err := pastThreadReadResponse(t.Context(), hubcore.WebConfig{Past: past}, appwire.ThreadReadParams{
		Ref: "local:" + id, IncludeTurns: true, TurnWindow: &appwire.ThreadTurnWindow{Turn: "turn_empty"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("saved session was not found")
	}
	if len(response.Thread.Turns) != 1 {
		t.Fatalf("turns = %+v, want one selected turn shell", response.Thread.Turns)
	}
	if turn := response.Thread.Turns[0]; turn.ID != "turn_empty" || len(turn.Items) != 0 {
		t.Fatalf("selected turn = %+v, want empty turn_empty shell", turn)
	}
}

func TestFlagDaySavedReadDefaultsToBoundedItems(t *testing.T) {
	cfg, seeded := seedBoundedPastThread(t)
	params := appwire.ThreadReadParams{
		Ref: seeded.Ref, IncludeTurns: true,
	}
	response, found := requirePastThreadReadResponse(t, cfg, params)
	if !found {
		t.Fatal("default saved item read did not find seeded thread")
	}

	itemCount := 0
	for _, turn := range response.Thread.Turns {
		itemCount += len(turn.Items)
	}
	if itemCount > appwire.TranscriptItemPageLimit {
		t.Fatalf("default saved read returned %d items, want at most %d", itemCount, appwire.TranscriptItemPageLimit)
	}
	if response.OlderCursor == "" {
		t.Fatal("default saved item read omitted opaque older cursor for truncated history")
	}
	for turnIndex, turn := range response.Thread.Turns {
		for itemIndex, item := range turn.Items {
			if item.Position == nil {
				t.Fatalf("default saved item turn %d item %d has no position", turnIndex, itemIndex)
			}
			if item.TranscriptKey == "" {
				t.Fatalf("default saved item turn %d item %d has no transcript key", turnIndex, itemIndex)
			}
		}
	}
}

// TestPastThreadReadsNameAReservedTurnAcrossItemPages pins the turn identity
// a saved session answers with across the bounded read and continuation.
//
// The turn at stake carries a persisted reserved id (appwire.ClientMutationTurnID,
// kata rk09), which lives outside the entry-index namespace by design.
func TestPastThreadReadsNameAReservedTurnAcrossItemPages(t *testing.T) {
	cfg, ref, reserved := seedPastThreadWithReservedTurnID(t)

	full, ok := requirePastThreadForRead(t, cfg, appwire.ThreadReadParams{Ref: ref, IncludeTurns: true})
	if !ok {
		t.Fatal("past thread not found")
	}
	// Four user+assistant exchanges are four logical turns; the last one
	// carries the reserved id its client-authored user input persisted.
	fullIDs := threadTurnIDs(full.Turns)
	if len(fullIDs) != 4 || fullIDs[3] != reserved {
		t.Fatalf("full read turn IDs = %v, want the persisted %q at the last logical turn", fullIDs, reserved)
	}

	windowed, ok := requirePastThreadReadResponse(t, cfg, appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemLimit: 3})
	if !ok {
		t.Fatal("past thread not found")
	}
	if len(flattenTestItems(windowed.Thread.Turns)) != 3 || windowed.OlderCursor == "" {
		t.Fatalf("item thread/read = %d items (cursor %q), want 3 items and continuation", len(flattenTestItems(windowed.Thread.Turns)), windowed.OlderCursor)
	}

	page, ok := requirePastThreadTurnsList(t, cfg, appwire.ThreadTurnsListParams{Ref: ref, Cursor: windowed.OlderCursor, ItemLimit: 3})
	if !ok {
		t.Fatal("past thread not found")
	}
	if len(flattenTestItems(page.Data)) != 3 {
		t.Fatalf("thread/turns/list = %d items, want 3", len(flattenTestItems(page.Data)))
	}
}

func threadTurnIDs(turns []appwire.Turn) []string {
	ids := make([]string, len(turns))
	for i := range turns {
		ids[i] = turns[i].ID
	}
	return ids
}

// seedPastThreadWithReservedTurnID writes a dormant local session whose fourth
// user input was a client-authored reply, so its turn carries the reserved id
// the daemon persisted for it.
func seedPastThreadWithReservedTurnID(t *testing.T) (hubcore.WebConfig, string, string) {
	t.Helper()
	now := time.Unix(1700000000, 0).UTC()
	reserved := appwire.ClientMutationTurnID(2)
	meta := schema.SessionMeta{
		ProfileID: "openai", Model: "gpt-5", TurnCount: 8,
		EnvInfo: schema.EnvironmentInfo{WorkingDir: "/tmp/project"}, CreatedAt: now, UpdatedAt: now,
	}
	entries := make([]schema.Turn, 0, 8)
	for i := range 4 {
		user := schema.NewTurn(schema.TurnUserInput, llm.User("in"))
		if i == 3 {
			user.ClientMutationID = "reply-1"
			user.StableTurnID = reserved
		}
		entries = append(entries, user, schema.NewTurn(schema.TurnAssistant, llm.Assistant("out")))
	}
	idx, sessionID, _ := seedPastProjectState(t, "project-reserved", "02wMz5Txv47YP64RR3B9YJ", meta, func(stateDir, sessionID string) {
		seedPastJournal(t, stateDir, sessionID, "", meta, entries...)
	})
	return hubcore.WebConfig{Past: idx}, "local:" + sessionID, reserved
}

// TestPastThreadReadQuarantinesOneUnknownTurnField pins what a daemonless
// read does with a record this binary does not fully understand — the shape
// an older evener-hub sees once a newer evener CLI has added a schema.Turn
// field. transcript.DecodeEntry still rejects the record
// (DisallowUnknownFields), but the transcript index quarantines it: it
// projects as one visible "unreadable entry" item naming why, and the rest of
// the session's history stays readable. A single entry that deterministically
// fails to project is quarantined; the failed-history state is only for
// rebuild and infrastructure failures (the transcript read model's final
// contract decision 6).
func TestPastThreadReadQuarantinesOneUnknownTurnField(t *testing.T) {
	cfg, params := seedBoundedPastThread(t)
	entry, ok := pastEntryForRead(cfg, params)
	if !ok {
		t.Fatal("past thread not found")
	}
	path := filepath.Join(entry.StateDir, "sessions", entry.Row().ID+".transcript.jsonl")
	appendUnknownTurnField(t, path)

	resp, found := requirePastThreadReadResponse(t, cfg, params)
	if !found {
		t.Fatal("past thread/read did not find the session")
	}
	items := flattenTestItems(resp.Thread.Turns)
	if len(items) < 2 {
		t.Fatalf("past thread/read items = %d, want the saved history before the unreadable entry", len(items))
	}
	last := items[len(items)-1]
	if !strings.Contains(last.Text, "future_field_an_old_binary_lacks") {
		t.Fatalf("last item = %+v, want the unreadable entry naming the unknown field", last)
	}
	if items[len(items)-2].CallID != "call_img" {
		t.Fatalf("item before the unreadable entry = %+v, want the saved screenshot call", items[len(items)-2])
	}

	page, found := requirePastThreadTurnsList(t, cfg, appwire.ThreadTurnsListParams{Ref: params.Ref, ItemLimit: 1})
	if !found {
		t.Fatal("past thread/turns/list did not find the session")
	}
	if pageItems := flattenTestItems(page.Data); len(pageItems) != 1 || !strings.Contains(pageItems[0].Text, "future_field_an_old_binary_lacks") {
		t.Fatalf("past thread/turns/list items = %+v, want the unreadable entry", pageItems)
	}
}

// appendUnknownTurnField appends one more, otherwise well-formed, transcript
// entry whose nested turn object carries a field no schema.Turn in this
// build declares — the exact shape a transcript written by a newer evener
// binary presents to an older one.
func appendUnknownTurnField(t *testing.T, path string) {
	t.Helper()
	line := `{"kind":"entry","seq":200,"turn":{"kind":"ASSISTANT","message":{"role":"assistant","content":[{"kind":"text","text":"hi"}]},"future_field_an_old_binary_lacks":"x"}}` + "\n"
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close() //nolint:errcheck // test cleanup; write error already caught below
	if _, err := f.WriteString(line); err != nil {
		t.Fatal(err)
	}
}

type taskAggregateScriptedAdapter struct{}

func (taskAggregateScriptedAdapter) Name() string { return "openai" }

func (taskAggregateScriptedAdapter) Complete(context.Context, llm.Request) (llm.Response, error) {
	return llm.Response{Message: llm.Assistant("done")}, nil
}

func (taskAggregateScriptedAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func TestPastThreadReadProjectsPersistedTaskAggregate(t *testing.T) {
	cfg, sessionID, stateDir := seedPastSessionWithTasks(t, []task.TaskInput{
		{Type: task.TaskTypeImplement, Description: "one", Prompt: "one"},
		{Type: task.TaskTypeVerify, Description: "two", Prompt: "two"},
	})
	store := task.NewTaskStore(stateDir, sessionID)
	if err := store.Load(); err != nil {
		t.Fatalf("load persisted tasks: %v", err)
	}
	if _, err := store.Update([]task.TaskUpdate{{ID: 1, Status: task.TaskDone}}); err != nil {
		t.Fatalf("complete persisted task: %v", err)
	}

	thread, ok, err := pastThreadForRead(context.Background(), cfg, appwire.ThreadReadParams{Ref: "local:" + sessionID})
	if err != nil || !ok {
		t.Fatalf("pastThreadForRead: thread=%+v found=%v err=%v", thread, ok, err)
	}
	want := &appwire.TaskAggregate{Total: 2, Done: 1, Remaining: 1}
	if thread.Evener.Tasks == nil || *thread.Evener.Tasks != *want {
		t.Fatalf("persisted task aggregate=%+v, want %+v", thread.Evener.Tasks, want)
	}
}

func TestPastThreadReadProjectsFirstInProgressTask(t *testing.T) {
	cfg, sessionID, stateDir := seedPastSessionWithTasks(t, []task.TaskInput{
		{Type: task.TaskTypeImplement, Description: "first current", Prompt: "one"},
		{Type: task.TaskTypeVerify, Description: "second current", Prompt: "two"},
	})
	store := task.NewTaskStore(stateDir, sessionID)
	if err := store.Load(); err != nil {
		t.Fatalf("load persisted tasks: %v", err)
	}
	items := store.View()
	for i := range items {
		items[i].Status = task.TaskInProgress
	}
	data, err := json.Marshal(items)
	if err != nil {
		t.Fatalf("marshal persisted tasks: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "tasks", sessionID+".json"), data, 0o644); err != nil {
		t.Fatalf("write persisted tasks: %v", err)
	}

	thread, ok, err := pastThreadForRead(context.Background(), cfg, appwire.ThreadReadParams{Ref: "local:" + sessionID})
	if err != nil || !ok {
		t.Fatalf("pastThreadForRead: found=%v err=%v", ok, err)
	}
	if thread.Evener.Tasks == nil || thread.Evener.Tasks.Current == nil || thread.Evener.Tasks.Current.ID != 1 || thread.Evener.Tasks.Current.Description != "first current" {
		t.Fatalf("persisted current task = %+v, want first in-progress task", thread.Evener.Tasks)
	}
}

func TestPastThreadReadProjectsPersistedGoal(t *testing.T) {
	cfg, sessionID, _ := seedPastSessionWithTasks(t, nil)
	entry, ok := cfg.Past.Find(sessionID)
	if !ok {
		t.Fatal("past entry not found")
	}
	updatePastDetail(t, entry, func(meta *schema.SessionMeta) {
		meta.Goal = &schema.GoalSnapshot{Objective: "past goal objective", Status: "active", Iterations: 2}
	})

	thread, err := pastEntryThread(context.Background(), cfg, entry, pastThreadMeta(t, entry), false)
	if err != nil {
		t.Fatalf("pastEntryThread: %v", err)
	}
	if thread.Evener.Goal == nil || thread.Evener.Goal.Objective != "past goal objective" || thread.Evener.Goal.Status != "active" || thread.Evener.Goal.Iterations != 2 {
		t.Fatalf("persisted goal = %+v, want objective/status/iterations", thread.Evener.Goal)
	}
}

func TestPastThreadReadTaskAggregatePreservesAbsentAndZero(t *testing.T) {
	t.Run("missing task file is unknown", func(t *testing.T) {
		cfg, sessionID, _ := seedPastSessionWithTasks(t, nil)
		thread, ok, err := pastThreadForRead(context.Background(), cfg, appwire.ThreadReadParams{Ref: "local:" + sessionID})
		if err != nil || !ok {
			t.Fatalf("pastThreadForRead: found=%v err=%v", ok, err)
		}
		if thread.Evener.Tasks != nil {
			t.Fatalf("missing task aggregate=%+v, want nil", thread.Evener.Tasks)
		}
	})

	t.Run("present empty task file is zero", func(t *testing.T) {
		cfg, sessionID, _ := seedPastSessionWithTasks(t, []task.TaskInput{})
		thread, ok, err := pastThreadForRead(context.Background(), cfg, appwire.ThreadReadParams{Ref: "local:" + sessionID})
		if err != nil || !ok {
			t.Fatalf("pastThreadForRead: found=%v err=%v", ok, err)
		}
		if thread.Evener.Tasks == nil || thread.Evener.Tasks.Total != 0 || thread.Evener.Tasks.Done != 0 {
			t.Fatalf("empty-file task aggregate=%+v, want present zero", thread.Evener.Tasks)
		}
	})
}

func TestTaskAggregateMalformedPersistedStoreMatchesLiveAndColdUnknown(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-live-0000000000")
	workDir := t.TempDir()
	client := llm.NewClient()
	client.Register(taskAggregateScriptedAdapter{})
	profile := provider.NewOpenAIProfile("gpt-5.2")
	environment := execenv.NewLocalExecutionEnvironment(workDir)
	sess, err := agent.NewSession(client, profile, environment, agent.SessionConfig{
		StateDir: stateDir,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })

	tasksPath := filepath.Join(stateDir, "tasks", sess.ID()+".json")
	meta := sess.Meta()
	sess.Close()
	if err := os.MkdirAll(filepath.Dir(tasksPath), 0o755); err != nil {
		t.Fatalf("mkdir task store: %v", err)
	}
	if err := os.WriteFile(tasksPath, []byte("{malformed task JSON"), 0o644); err != nil {
		t.Fatalf("write malformed task store: %v", err)
	}
	sess, err = agent.RestoreSessionFromMetaWithConfig(client, profile, environment, meta, agent.RestoreSessionConfig{StateDir: stateDir})
	if err != nil {
		t.Fatalf("restore session with malformed task store: %v", err)
	}
	if _, err := sess.TasksWithError(); err == nil {
		t.Fatal("malformed task store load unexpectedly succeeded")
	}

	// This is the same live producer shape wired by cmd/evener/serve.go. A load
	// failure is unavailable aggregate data, while a valid empty View remains a
	// present zero aggregate.
	live := server.NewServer(server.ServerConfig{})
	setAppIdentity(t, live, "local", sess.ID())
	seedDaemonStatus(live, server.StatusInfo{SessionID: sess.ID(), State: "idle", Model: sess.Profile().Model(), Profile: sess.Profile().ID(), WorkingDir: workDir})
	live.SetThreadEnvelopeSource(sessionTaskEnvelopeSource{sess: sess})
	live.RefreshThreadEnvelope()
	conn := live.AppServer().NewConnection("test")
	conn.HandleMessage(context.Background(), appwire.RequestMessage(appwire.NewIntID(1), appwire.MethodInitialize, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}))
	response := conn.HandleMessage(context.Background(), appwire.RequestMessage(appwire.NewIntID(2), appwire.MethodThreadRead, appwire.ThreadReadParams{Ref: "local:" + sess.ID()}))
	liveRead, ok := response.Response.Result.(appwire.ThreadReadResponse)
	if !ok {
		t.Fatalf("live thread/read result=%T", response.Response.Result)
	}

	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	coldRead, found, err := pastThreadForRead(context.Background(), hubcore.WebConfig{Past: past}, appwire.ThreadReadParams{Ref: "local:" + sess.ID()})
	if err != nil || !found {
		t.Fatalf("cold thread/read: found=%v err=%v", found, err)
	}
	if liveRead.Thread.Evener.Tasks != nil {
		t.Fatalf("live malformed task aggregate=%+v, want unknown", liveRead.Thread.Evener.Tasks)
	}
	if coldRead.Evener.Tasks != nil {
		t.Fatalf("cold malformed task aggregate=%+v, want unknown", coldRead.Evener.Tasks)
	}
}

// sessionTaskEnvelopeSource mirrors cmd/evener/serve.go's live envelope source for
// the one facet this test asserts on. Everything else reports the zero value a
// daemon with nothing to say reports.
type sessionTaskEnvelopeSource struct{ sess *agent.Session }

func (s sessionTaskEnvelopeSource) LatestExecutionTurnID() string {
	return s.sess.LatestExecutionTurnID()
}

func (s sessionTaskEnvelopeSource) ContextStatus() (server.ContextMetrics, float64) {
	return server.ContextMetrics{}, 0
}
func (s sessionTaskEnvelopeSource) DetailedStatus() server.DetailedStatus {
	return server.DetailedStatus{}
}
func (s sessionTaskEnvelopeSource) SessionMeta() schema.SessionMeta { return schema.SessionMeta{} }
func (s sessionTaskEnvelopeSource) FailedToolCalls() (int, bool)    { return 0, false }
func (s sessionTaskEnvelopeSource) ReasoningInfo() (string, []string, bool, string) {
	return "", nil, false, ""
}
func (s sessionTaskEnvelopeSource) VisionModel() string { return "" }
func (s sessionTaskEnvelopeSource) WorkMetrics() (int64, *appwire.EvenerUsage, int64) {
	return 0, nil, 0
}
func (s sessionTaskEnvelopeSource) PendingEscalations() []appwire.SandboxEscalationRequested {
	return nil
}
func (s sessionTaskEnvelopeSource) PendingAskSnapshot() (*appwire.PendingQuestion, *appwire.PendingAskState) {
	return nil, nil
}

func (s sessionTaskEnvelopeSource) AwaitingAnswerState() (bool, string) {
	return s.sess.AwaitingAnswerState()
}
func (s sessionTaskEnvelopeSource) RestingFailure() *appwire.ThreadFailure {
	return nil
}
func (s sessionTaskEnvelopeSource) ClientMutationProjectionSnapshot() (appwire.QueueState, []appwire.PendingMutation, uint64) {
	return appwire.QueueState{}, nil, 0
}

// TaskAggregate is the shape wired by cmd/evener/serve.go: a load failure is
// unavailable task state (nil), never an authoritative empty list.
func (s sessionTaskEnvelopeSource) TaskAggregate() *appwire.TaskAggregate {
	tasks, err := s.sess.TasksWithError()
	if err != nil {
		return nil
	}
	summary := task.Summarize(tasks)
	aggregate := &appwire.TaskAggregate{Total: summary.Total, Done: summary.Done}
	if summary.Current != nil {
		aggregate.Current = &appwire.TaskSummary{ID: summary.Current.ID, Description: summary.Current.Description}
	}
	return aggregate
}

// TestPastThreadReadProjectsPersistedAgentNotesAndURLs mirrors
// TestPastThreadReadProjectsPersistedGoal (app_threadread_tasks_test.go):
// stored human/agent notes and the URL list project into the past thread
// snapshot; an empty stored state reads as absent, never invented.
func TestPastThreadReadProjectsPersistedAgentNotesAndURLs(t *testing.T) {
	cfg, sessionID, _ := seedPastSessionWithTasks(t, nil)
	entry, ok := cfg.Past.Find(sessionID)
	if !ok {
		t.Fatal("past entry not found")
	}
	updatePastDetail(t, entry, func(meta *schema.SessionMeta) {
		meta.HumanNote = "human hello"
		meta.AgentNote = "agent hello"
		meta.SessionURLs = []schema.SessionURL{
			{ID: "u1", URL: "https://x.test/y", Label: "x", AddedBy: "agent", AddedAt: 7},
		}
	})

	thread, err := pastEntryThread(context.Background(), cfg, entry, pastThreadMeta(t, entry), false)
	if err != nil {
		t.Fatalf("pastEntryThread: %v", err)
	}
	// Metadata is only a human-note projection, never a cutover import source.
	if thread.Evener.HumanNote != "" || thread.Evener.AgentNote != "agent hello" {
		t.Fatalf("persisted notes = %q/%q, want empty/agent hello", thread.Evener.HumanNote, thread.Evener.AgentNote)
	}
	if len(thread.Evener.SessionURLs) != 1 {
		t.Fatalf("persisted urls = %+v, want one entry", thread.Evener.SessionURLs)
	}
	got := thread.Evener.SessionURLs[0]
	if got.ID != "u1" || got.URL != "https://x.test/y" || got.Label != "x" || got.AddedBy != "agent" || got.AddedAt != 7 {
		t.Fatalf("persisted url = %+v, want u1/https://x.test/y/x/agent/7", got)
	}
	if !thread.Evener.Capabilities.SharedNotes {
		t.Fatal("past thread capabilities miss SharedNotes")
	}
	// The projection must not alias the stored meta: mutating the served
	// snapshot must leave the past index's SessionMeta unchanged.
	thread.Evener.SessionURLs[0].URL = "mutated"
	stored, err := entry.MetaFor()
	if err != nil {
		t.Fatal(err)
	}
	if stored.SessionURLs[0].URL != "https://x.test/y" {
		t.Fatal("past notes projection aliases stored meta")
	}
}

// TestPastThreadForListToleratesCorruptMutationJournal guards the roster path:
// pastEntryThreadForList runs once per past entry and every sibling per-entry
// read in it degrades instead of aborting, but the canonical human-note read
// used to hard-fail on any error. One session with an undecodable
// mutations/<id>.json must therefore read as "no canonical note" (and keep its
// other metadata) rather than failing the entire session list.
func TestPastThreadForListToleratesCorruptMutationJournal(t *testing.T) {
	cfg, sessionID, stateDir := seedPastSessionWithTasks(t, nil)
	entry, ok := cfg.Past.Find(sessionID)
	if !ok {
		t.Fatal("past entry not found")
	}
	updatePastDetail(t, entry, func(meta *schema.SessionMeta) { meta.AgentNote = "agent hello" })
	journal := filepath.Join(stateDir, "mutations", sessionID+".json")
	if err := os.MkdirAll(filepath.Dir(journal), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(journal, []byte("{ this is not a decodable snapshot"), 0o600); err != nil {
		t.Fatal(err)
	}

	thread, err := pastEntryThreadForList(context.Background(), cfg, entry)
	if err != nil {
		t.Fatalf("pastEntryThreadForList with a corrupt journal: %v", err)
	}
	if thread.Evener.HumanNote != "" {
		t.Fatalf("corrupt journal invented human note %q", thread.Evener.HumanNote)
	}
	if thread.Evener.AgentNote != "agent hello" {
		t.Fatalf("entry metadata dropped: agent note = %q", thread.Evener.AgentNote)
	}
}

// TestPastThreadForListReadsNoteFromStrictRejectedSnapshot pins the roster's
// use of the lightweight projection read: a well-formed document the strict
// authority decode refuses (an unknown top-level field) still contributes its
// top-level human note to the read-only list. That is what proves the
// per-entry roster read no longer strict-decodes the mutations journal; under
// the strict reader the roster would degrade to "no canonical note" and this
// would fail.
func TestPastThreadForListReadsNoteFromStrictRejectedSnapshot(t *testing.T) {
	cfg, sessionID, stateDir := seedPastSessionWithTasks(t, nil)
	entry, ok := cfg.Past.Find(sessionID)
	if !ok {
		t.Fatal("past entry not found")
	}
	dir := filepath.Join(stateDir, "mutations")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	data := fmt.Sprintf(
		`{"unknown_notes_state":true,"version":1,"session_id":%q,"human_note":"roster light","accepted_turns":0,"journal":{},"input_queue":[],"queue_revision":0,"next_turn_sequence":0,"next_queue_entry_sequence":0,"budget_reservations":{},"pending_executions":{}}`,
		sessionID)
	if err := os.WriteFile(filepath.Join(dir, sessionID+".json"), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := agent.ReadCanonicalHumanNote(stateDir, sessionID); err == nil {
		t.Fatal("strict reader accepted the fixture; the roster contrast needs a document it rejects")
	}

	thread, err := pastEntryThreadForList(context.Background(), cfg, entry)
	if err != nil {
		t.Fatalf("pastEntryThreadForList: %v", err)
	}
	if thread.Evener.HumanNote != "roster light" {
		t.Fatalf("roster human note = %q, want %q", thread.Evener.HumanNote, "roster light")
	}
}

func TestPastThreadReadNotesAbsentWhenUnset(t *testing.T) {
	cfg, sessionID, _ := seedPastSessionWithTasks(t, nil)
	entry, ok := cfg.Past.Find(sessionID)
	if !ok {
		t.Fatal("past entry not found")
	}
	thread, err := pastEntryThread(context.Background(), cfg, entry, pastThreadMeta(t, entry), false)
	if err != nil {
		t.Fatalf("pastEntryThread: %v", err)
	}
	if thread.Evener.HumanNote != "" || thread.Evener.AgentNote != "" {
		t.Fatalf("unset notes = %q/%q, want empty", thread.Evener.HumanNote, thread.Evener.AgentNote)
	}
	if thread.Evener.SessionURLs != nil {
		t.Fatalf("unset urls = %+v, want nil", thread.Evener.SessionURLs)
	}
}

func TestPastThreadReadCanonicalHumanNote(t *testing.T) {
	for _, note := range []string{"saved", ""} {
		t.Run(note, func(t *testing.T) {
			cfg, sessionID, _ := seedPastSessionWithTasks(t, nil)
			entry, ok := cfg.Past.Find(sessionID)
			if !ok {
				t.Fatal("past entry not found")
			}
			updatePastDetail(t, entry, func(meta *schema.SessionMeta) { meta.HumanNote = "stale metadata" })
			dir := filepath.Join(entry.StateDir, "mutations")
			if err := os.MkdirAll(dir, 0755); err != nil {
				t.Fatal(err)
			}
			data := []byte(fmt.Sprintf(`{"version":1,"session_id":%q,"human_note":%q,"accepted_turns":0,"journal":{},"input_queue":[],"queue_revision":0,"next_turn_sequence":0,"next_queue_entry_sequence":0,"budget_reservations":{},"pending_executions":{}}`, sessionID, note))
			path := filepath.Join(dir, sessionID+".json")
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			thread, err := pastEntryThread(context.Background(), cfg, entry, pastThreadMeta(t, entry), false)
			if err != nil {
				t.Fatal(err)
			}
			if thread.Evener.HumanNote != note {
				t.Fatalf("past note = %q, want committed %q", thread.Evener.HumanNote, note)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(after, data) {
				t.Fatal("past read rewrote journal")
			}
		})
	}
}

// A legacy session's hub-side metadata predates the write-path strip: the agent
// note and the URL fields are projected straight onto the wire for the roster,
// which the TUI prints directly, so the projection sanitizes them rather than
// trusting what was persisted (roborev's fifth round).
func TestPastThreadListSanitizesLegacyAgentNoteAndURLs(t *testing.T) {
	cfg, sessionID, _ := seedPastSessionWithTasks(t, nil)
	entry, ok := cfg.Past.Find(sessionID)
	if !ok {
		t.Fatal("past entry not found")
	}
	const payload = "\x1b]0;owned\x07note\u009b31m\u0085"
	updatePastDetail(t, entry, func(meta *schema.SessionMeta) {
		meta.AgentNote = payload
		meta.SessionURLs = []schema.SessionURL{{
			ID: "u\x1b1", URL: "https://x.test/a\u0085b", Label: payload, AddedBy: "agent", AddedAt: 7,
		}}
	})

	thread, err := pastEntryThreadForList(context.Background(), cfg, entry)
	if err != nil {
		t.Fatalf("pastEntryThreadForList: %v", err)
	}
	assertPlain := func(surface, text string) {
		t.Helper()
		for _, r := range text {
			if unicode.IsControl(r) && r != '\n' {
				t.Fatalf("%s = %q carries control rune %U", surface, text, r)
			}
		}
	}
	assertPlain("projected agent note", thread.Evener.AgentNote)
	if len(thread.Evener.SessionURLs) != 1 {
		t.Fatalf("projected urls = %+v, want one entry", thread.Evener.SessionURLs)
	}
	assertPlain("projected URL", thread.Evener.SessionURLs[0].URL)
	assertPlain("projected URL id", thread.Evener.SessionURLs[0].ID)
	assertPlain("projected URL label", thread.Evener.SessionURLs[0].Label)
	if !strings.Contains(thread.Evener.AgentNote, "note") {
		t.Fatalf("projected agent note %q lost its text", thread.Evener.AgentNote)
	}
}
