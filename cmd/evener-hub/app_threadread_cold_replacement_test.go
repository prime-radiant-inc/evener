package hub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appitempaging"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
)

// The pair a Clear leaves behind: the client keeps coldPreClearThreadID's
// workspace ref while the replacement session owns the live thread.
const (
	coldPreClearThreadID    = "02wMz5Txv1C3Hut0M8GCeB"
	coldReplacementThreadID = "02wMz5Txv1C3Hut0M8GCeC"
)

// seedPastAnswerJournal writes one saved session whose transcript answers
// with the given text, so a cold read's answer names which journal served it.
func seedPastAnswerJournal(t *testing.T, stateDir, sessionID, answer string) {
	t.Helper()
	now := time.Unix(1700000000, 0).UTC()
	seedPastJournal(t, stateDir, sessionID, "", schema.SessionMeta{
		ProfileID: "openai", Model: "gpt-5", TurnCount: 1,
		EnvInfo: schema.EnvironmentInfo{WorkingDir: "/tmp/project"}, CreatedAt: now, UpdatedAt: now,
	},
		schema.NewTurn(schema.TurnUserInput, llm.User("question")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant(answer)),
		// A trailing row gives a page boundary after the answer.
		schema.NewTurn(schema.TurnUserInput, llm.User("follow-up")),
	)
}

// coldReplacementFixture is a cleared session: the pre-Clear journal and its
// replacement's journal are both saved, and the replacement's daemon has
// retired (the local source is registered and lists no live entry).
func coldReplacementFixture(t *testing.T) (hubcore.WebConfig, *appsource.Registry) {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-cleared-0000000000")
	seedPastAnswerJournal(t, stateDir, coldPreClearThreadID, "pre-clear answer")
	seedPastAnswerJournal(t, stateDir, coldReplacementThreadID, "replacement answer")
	sources := appsource.NewRegistry()
	sources.Add(appsource.NewLocalDaemonSource(appwire.LocalSourceID, func() []rendezvous.Entry { return nil }, nil))
	return hubcore.WebConfig{Past: newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))}, sources
}

// dispatchColdRPC sends one request through the hub's real router.
func dispatchColdRPC[T any](t *testing.T, cfg hubcore.WebConfig, sources *appsource.Registry, method string, params any) T {
	t.Helper()
	server := newHubAppServer(cfg, sources)
	value, err := server.Router().Dispatch(t.Context(), appwire.Request{
		ID: appwire.NewIntID(1), Method: method, Params: mustPagingJSON(t, params),
	})
	if err != nil {
		t.Fatalf("%s %+v: %v", method, params, err)
	}
	response, ok := value.(T)
	if !ok {
		t.Fatalf("%s response = %T", method, value)
	}
	return response
}

func dispatchColdThreadRead(t *testing.T, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.ThreadReadParams) appwire.ThreadReadResponse {
	t.Helper()
	return dispatchColdRPC[appwire.ThreadReadResponse](t, cfg, sources, appwire.MethodThreadRead, params)
}

// savedItemPositions is the absolute position of every positioned item in the
// thread, in page order.
func savedItemPositions(thread appwire.Thread) []appwire.ThreadItemPosition {
	var positions []appwire.ThreadItemPosition
	for _, turn := range thread.Turns {
		for _, item := range turn.Items {
			if item.Position != nil {
				positions = append(positions, *item.Position)
			}
		}
	}
	return positions
}

// Every cold read that passes the RPC params through resolves its journal
// through localPastThreadID, so its precedence is the whole read surface's:
// an explicit threadId names the session, and the ref decides only whether this
// hub's saved-journal index answers.
func TestLocalPastThreadIDPrecedence(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		params  appwire.ThreadReadParams
		want    string
		wantErr bool
	}{
		{name: "ref only", params: appwire.ThreadReadParams{Ref: "local:" + coldPreClearThreadID}, want: coldPreClearThreadID},
		{name: "threadId only", params: appwire.ThreadReadParams{ThreadID: coldReplacementThreadID}, want: coldReplacementThreadID},
		{name: "ref and agreeing threadId", params: appwire.ThreadReadParams{Ref: "local:" + coldPreClearThreadID, ThreadID: coldPreClearThreadID}, want: coldPreClearThreadID},
		{name: "replacement threadId wins", params: appwire.ThreadReadParams{Ref: "local:" + coldPreClearThreadID, ThreadID: coldReplacementThreadID}, want: coldReplacementThreadID},
		{name: "padded replacement threadId", params: appwire.ThreadReadParams{Ref: "local:" + coldPreClearThreadID, ThreadID: "  " + coldReplacementThreadID + " "}, want: coldReplacementThreadID},
		{name: "remote ref stays remote", params: appwire.ThreadReadParams{Ref: "hub-b:" + coldPreClearThreadID}, wantErr: true},
		{name: "remote ref with a threadId", params: appwire.ThreadReadParams{Ref: "hub-b:" + coldPreClearThreadID, ThreadID: coldReplacementThreadID}, wantErr: true},
		{name: "unparseable ref", params: appwire.ThreadReadParams{Ref: "not a ref", ThreadID: coldReplacementThreadID}, wantErr: true},
		{name: "empty", params: appwire.ThreadReadParams{}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := localPastThreadID(tc.params)
			if ok == tc.wantErr {
				t.Fatalf("localPastThreadID(%+v) = %q, %v; want err %v", tc.params, got, ok, tc.wantErr)
			}
			if !tc.wantErr && got != tc.want {
				t.Fatalf("localPastThreadID(%+v) = %q, want %q", tc.params, got, tc.want)
			}
		})
	}
}

// Clear keeps the client's workspace ref while the replacement session gets a
// new id, so the ref's own thread ID is the pre-Clear session that the
// replacement superseded. A reconnecting client reads the workspace ref beside
// the replacement's threadId; once the replacement's daemon has retired, its
// journal is the one that answers.
func TestColdThreadReadReplacementThreadIDWinsOverWorkspaceRef(t *testing.T) {
	cfg, sources := coldReplacementFixture(t)

	response := dispatchColdThreadRead(t, cfg, sources, appwire.ThreadReadParams{
		Ref: "local:" + coldPreClearThreadID, ThreadID: coldReplacementThreadID, IncludeTurns: true, ItemLimit: 40,
	})
	if response.Thread.ID != coldReplacementThreadID {
		t.Fatalf("cold read served %q, want the replacement session %q", response.Thread.ID, coldReplacementThreadID)
	}
	texts := itemTexts(response.Thread.Turns)
	if !slices.Contains(texts, "replacement answer") || slices.Contains(texts, "pre-clear answer") {
		t.Fatalf("cold read turns = %q, want only the replacement journal's answer", texts)
	}
}

// The ordinary saved read still resolves the workspace ref it was given: a
// caller that passes no threadId reads the pre-Clear journal the ref names.
func TestColdThreadReadWithoutThreadIDReadsTheRefsJournal(t *testing.T) {
	cfg, sources := coldReplacementFixture(t)

	response := dispatchColdThreadRead(t, cfg, sources, appwire.ThreadReadParams{
		Ref: "local:" + coldPreClearThreadID, IncludeTurns: true, ItemLimit: 40,
	})
	if response.Thread.ID != coldPreClearThreadID {
		t.Fatalf("cold read served %q, want the ref's own session %q", response.Thread.ID, coldPreClearThreadID)
	}
	texts := itemTexts(response.Thread.Turns)
	if !slices.Contains(texts, "pre-clear answer") || slices.Contains(texts, "replacement answer") {
		t.Fatalf("cold read turns = %q, want only the ref journal's answer", texts)
	}
}

// thread/turns/list converts its params into a read request, so it resolves the
// saved journal through the same rule. The page boundary comes from the
// replacement's own journal: a position is only meaningful inside the snapshot
// it was minted from, so a page that answered from the pre-Clear session
// refuses it as stale.
func TestColdTurnsListReplacementThreadIDWinsOverWorkspaceRef(t *testing.T) {
	cfg, sources := coldReplacementFixture(t)
	replacementRead := dispatchColdThreadRead(t, cfg, sources, appwire.ThreadReadParams{
		Ref: "local:" + coldReplacementThreadID, IncludeTurns: true, ItemLimit: 40,
	})
	positions := savedItemPositions(replacementRead.Thread)
	if len(positions) == 0 {
		t.Fatal("replacement journal page carries no positioned items")
	}
	boundary := slices.MaxFunc(positions, appitempaging.ComparePosition)
	page := dispatchColdRPC[appwire.ThreadTurnsListResponse](t, cfg, sources, appwire.MethodThreadTurnsList, appwire.ThreadTurnsListParams{
		Ref: "local:" + coldPreClearThreadID, ThreadID: coldReplacementThreadID, ItemLimit: 40, Before: &boundary,
	})
	texts := itemTexts(page.Data)
	if !slices.Contains(texts, "replacement answer") || slices.Contains(texts, "pre-clear answer") {
		t.Fatalf("saved turns page = %q, want only the replacement journal's answer", texts)
	}
}

// A windowed turns/list mints its continuation cursor from the journal it
// served, so spending that cursor with the same workspace ref and replacement
// threadId must reach the next page: a cursor is only meaningful inside the
// snapshot it was minted from, and that snapshot is the replacement's.
func TestColdTurnsListContinuationAfterClear(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-cleared-0000000000")
	seedPastAnswerJournal(t, stateDir, coldPreClearThreadID, "pre-clear answer")
	// The replacement's journal is long enough that one windowed page cannot
	// hold it, so the first page owes the client a continuation.
	now := time.Unix(1700000000, 0).UTC()
	replacementTurns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("EARLY_MARKER "+strings.Repeat("x", 4096))),
	}
	for range 18 {
		replacementTurns = append(replacementTurns,
			schema.NewTurn(schema.TurnUserInput, llm.User(strings.Repeat("x", 4096))),
			schema.NewTurn(schema.TurnAssistant, llm.Assistant(strings.Repeat("y", 4096))),
		)
	}
	seedPastJournal(t, stateDir, coldReplacementThreadID, "", schema.SessionMeta{
		ProfileID: "openai", Model: "gpt-5", TurnCount: len(replacementTurns),
		EnvInfo: schema.EnvironmentInfo{WorkingDir: "/tmp/project"}, CreatedAt: now, UpdatedAt: now,
	}, replacementTurns...)
	sources := appsource.NewRegistry()
	sources.Add(appsource.NewLocalDaemonSource(appwire.LocalSourceID, func() []rendezvous.Entry { return nil }, nil))
	cfg := hubcore.WebConfig{Past: newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))}

	hub := newHubAppServer(cfg, sources)
	defer hub.Shutdown(t.Context())
	operations := &sessionOperations{cfg: cfg, sources: sources, server: hub, relays: newHubRelay(hub, cfg, sources)}
	params := appwire.ThreadTurnsListParams{
		Ref:               "local:" + coldPreClearThreadID,
		ThreadID:          coldReplacementThreadID,
		TurnWindow:        &appwire.ThreadTurnWindow{Latest: 19},
		WindowBudgetBytes: 16 << 10,
		MessageBytes:      64,
	}
	first, err := operations.turns(t.Context(), params)
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if first.Window == nil || first.Window.ContinuationCursor == "" {
		t.Fatalf("first page window = %+v, want the unwalked turns withheld with a continuation", first.Window)
	}
	if texts := itemTexts(first.Data); slices.ContainsFunc(texts, func(text string) bool { return strings.HasPrefix(text, "EARLY_MARKER") }) {
		t.Fatalf("first page already served the oldest turn, so the continuation proves nothing")
	}
	params.Cursor = first.Window.ContinuationCursor
	next, err := operations.turns(t.Context(), params)
	if err != nil {
		t.Fatalf("continuation page: %v", err)
	}
	if texts := itemTexts(next.Data); !slices.ContainsFunc(texts, func(text string) bool { return strings.HasPrefix(text, "x") }) || slices.Contains(texts, "pre-clear answer") {
		t.Fatalf("continuation page = %q, want the replacement journal's withheld turns", texts)
	}
	// The continued page's truncated item is fetchable with the workspace ref
	// alone, and its bytes come from the replacement journal the continuation
	// read: the ref names the pre-Clear journal, so a fetch that re-resolved by
	// ref would come back stale instead.
	item := truncatedItemWithCursor(t, appwire.ThreadReadResponse{Thread: appwire.Thread{Turns: next.Data}})
	fetched := fetchAllItemBytes(t, operations, params.Ref, item.FetchCursor)
	var restored appwire.ThreadItem
	if err := json.Unmarshal(fetched, &restored); err != nil {
		t.Fatalf("fetched bytes are not an item: %v", err)
	}
	if len(restored.Text) < 4096 || restored.Text == "pre-clear answer" {
		t.Fatalf("fetched item text = %d bytes, want the replacement journal's withheld turn", len(restored.Text))
	}
}

// evener/thread/history/items/fetch is another cold read that passes both
// fields through, and its positions are fenced to the incarnation they were
// minted under: a fetch answered from the pre-Clear journal refuses the
// replacement's positions as stale.
func TestColdHistoryItemsFetchReplacementThreadIDWinsOverWorkspaceRef(t *testing.T) {
	cfg, _ := coldReplacementFixture(t)
	// No source at all: the daemon that owned the thread is gone.
	sources := appsource.NewRegistry()
	replacementRead := dispatchColdThreadRead(t, cfg, sources, appwire.ThreadReadParams{
		Ref: "local:" + coldReplacementThreadID, IncludeTurns: true, ItemLimit: 40,
	})
	positions := savedItemPositions(replacementRead.Thread)
	if len(positions) == 0 {
		t.Fatal("replacement journal page carries no positioned items")
	}
	entry, ok := cfg.Past.Find(coldReplacementThreadID)
	if !ok {
		t.Fatal("replacement journal is not indexed")
	}
	var incarnation string
	if err := withPastServingView(t.Context(), entry, func(index pastTranscriptView, _ string) error {
		var err error
		incarnation, err = index.Incarnation()
		return err
	}); err != nil {
		t.Fatalf("replacement incarnation: %v", err)
	}

	fetch := dispatchColdRPC[appwire.ThreadHistoryItemsFetchResponse](t, cfg, sources, appwire.MethodThreadHistoryItemsFetch, appwire.ThreadHistoryItemsFetchParams{
		Ref: "local:" + coldPreClearThreadID, ThreadID: coldReplacementThreadID,
		Incarnation: incarnation, Positions: positions,
	})
	var texts []string
	for _, item := range fetch.Items {
		texts = append(texts, item.Text)
	}
	if !slices.Contains(texts, "replacement answer") || slices.Contains(texts, "pre-clear answer") {
		t.Fatalf("fetched items = %q, want only the replacement journal's answer", texts)
	}
}

// coldReplacementWithheldItem is the replacement turn's text: large enough
// that a bounded page hands the client a truncated item with a fetch cursor.
var coldReplacementWithheldItem = strings.Repeat("界", 40_000)

const (
	coldPreClearMarker    = "PRE_CLEAR_MARKER"
	coldReplacementMarker = "REPLACEMENT_MARKER"
)

// coldReplacementTruncatedFixture seeds the cleared pair with a replacement
// journal whose only item is too large for a bounded page.
func coldReplacementTruncatedFixture(t *testing.T) (hubcore.WebConfig, *appsource.Registry) {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-cleared-0000000000")
	seedPastAnswerJournal(t, stateDir, coldPreClearThreadID, "pre-clear answer")
	now := time.Unix(1700000000, 0).UTC()
	seedPastJournal(t, stateDir, coldReplacementThreadID, "", schema.SessionMeta{
		ProfileID: "openai", Model: "gpt-5", TurnCount: 2,
		EnvInfo: schema.EnvironmentInfo{WorkingDir: "/tmp/project"}, CreatedAt: now, UpdatedAt: now,
	},
		execution("turn_big", schema.NewTurn(schema.TurnAssistant, llm.Assistant(coldReplacementWithheldItem))),
		completedExecution("turn_big"),
	)
	sources := appsource.NewRegistry()
	sources.Add(appsource.NewLocalDaemonSource(appwire.LocalSourceID, func() []rendezvous.Entry { return nil }, nil))
	return hubcore.WebConfig{Past: newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))}, sources
}

// coldWindowedTruncatedItem reads one windowed page through operations and
// returns the truncated item it earned a fetch cursor for.
func coldWindowedTruncatedItem(t *testing.T, operations *sessionOperations, ref, threadID string) appwire.ThreadReadResponse {
	t.Helper()
	read, err := operations.read(t.Context(), appwire.ThreadReadParams{
		Ref: ref, ThreadID: threadID, IncludeTurns: true, ItemLimit: 1,
		TurnWindow: &appwire.ThreadTurnWindow{Turn: "turn_big"}, ItemTypes: []string{"agentMessage"}, MessageBytes: 64,
	}, false)
	if err != nil {
		t.Fatalf("windowed cold replacement read: %v", err)
	}
	if read.Thread.ID != coldReplacementThreadID {
		t.Fatalf("cold read served %q, want the replacement session %q", read.Thread.ID, coldReplacementThreadID)
	}
	return read
}

// truncatedItemWithCursor is the page's truncated item and its fetch cursor.
func truncatedItemWithCursor(t *testing.T, read appwire.ThreadReadResponse) appwire.ThreadItem {
	t.Helper()
	for _, item := range flattenTestItems(read.Thread.Turns) {
		if item.FetchCursor != "" && item.Truncated && item.TruncatedBytes != 0 {
			return item
		}
	}
	t.Fatalf("windowed cold read page = %+v, want one truncated item carrying a fetch cursor", read.Thread.Turns)
	return appwire.ThreadItem{}
}

// coldReplacementTruncatedRead serves one windowed cold read of the
// replacement journal whose page boundary truncates the session's only item,
// and returns the session operations that read it (they hold the retained
// cursor entry), the workspace ref the client keeps, and that item.
func coldReplacementTruncatedRead(t *testing.T) (*sessionOperations, string, appwire.ThreadItem) {
	t.Helper()
	cfg, sources := coldReplacementTruncatedFixture(t)
	operations := &sessionOperations{cfg: cfg, sources: sources}
	ref := "local:" + coldPreClearThreadID
	read := coldWindowedTruncatedItem(t, operations, ref, coldReplacementThreadID)
	return operations, ref, truncatedItemWithCursor(t, read)
}

// fetchedThreadItem drains a truncated item's fetch pages and decodes the item
// they reassemble.
func fetchedThreadItem(t *testing.T, operations *sessionOperations, ref, fetchCursor string) appwire.ThreadItem {
	t.Helper()
	return decodeFetchedThreadItem(t, fetchAllItemBytes(t, operations, ref, fetchCursor))
}

func decodeFetchedThreadItem(t *testing.T, fetched []byte) appwire.ThreadItem {
	t.Helper()
	var restored appwire.ThreadItem
	if err := json.Unmarshal(fetched, &restored); err != nil {
		t.Fatalf("fetched bytes are not an item: %v", err)
	}
	return restored
}

func requireFetchedReplacementItemBytes(t *testing.T, fetched []byte) {
	t.Helper()
	restored := decodeFetchedThreadItem(t, fetched)
	want := strings.TrimSpace(coldReplacementWithheldItem)
	if restored.Text != want {
		t.Fatalf("fetched item text = %d bytes, want the replacement turn's %d withheld bytes", len(restored.Text), len(want))
	}
}

// requireFetchedReplacementItem checks that fetchCursor reassembles the
// replacement turn's truncated text.
func requireFetchedReplacementItem(t *testing.T, operations *sessionOperations, ref, fetchCursor string) {
	t.Helper()
	requireFetchedReplacementItemBytes(t, fetchAllItemBytes(t, operations, ref, fetchCursor))
}

// retainedJournalForFetchCursor decodes fetchCursor and reports the journal
// recorded for its retained entry and whether the entry is still retained.
func retainedJournalForFetchCursor(t *testing.T, operations *sessionOperations, ref, fetchCursor string) (string, bool) {
	t.Helper()
	cursor, _, err := appitempaging.DecodeFetchCursorForRef(fetchCursor, ref)
	if err != nil {
		t.Fatalf("decode minted fetch cursor: %v", err)
	}
	return operations.canonicalItemStore().journalTarget(cursor.Token)
}

// requireRetainedJournal asserts that fetchCursor's retained entry still
// exists and recorded want as its journal.
func requireRetainedJournal(t *testing.T, operations *sessionOperations, ref, fetchCursor, want string) {
	t.Helper()
	got, ok := retainedJournalForFetchCursor(t, operations, ref, fetchCursor)
	if !ok || got != want {
		t.Fatalf("retained journal = %q (retained %t), want %q", got, ok, want)
	}
}

func newCompatAppWireClient(t *testing.T, operations *sessionOperations) *appwire.Client {
	t.Helper()
	transport, err := operations.server.NewInProcessTransport(t.Context())
	if err != nil {
		t.Fatalf("in-process AppWire transport: %v", err)
	}
	client := appwire.NewClient(transport)
	client.Start(t.Context())
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.Initialize(t.Context(), appwire.InitializeParams{}); err != nil {
		t.Fatalf("initialize AppWire client: %v", err)
	}
	return client
}

// fetchThreadReadItemBytes drains a truncated item's fetch pages through the
// registered AppWire thread/read handler and returns the reassembled bytes.
func fetchThreadReadItemBytes(t *testing.T, client *appwire.Client, ref, fetchCursor string) []byte {
	t.Helper()
	var got []byte
	for fetchCursor != "" {
		response, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref, FetchCursor: fetchCursor})
		if err != nil {
			t.Fatalf("thread/read fetch %s: %v", ref, err)
		}
		if response.Fetch == nil {
			t.Fatal("thread/read fetch response omitted fetch payload")
		}
		fragment, err := base64.StdEncoding.DecodeString(response.Fetch.Data)
		if err != nil {
			t.Fatalf("decode thread/read fetch page: %v", err)
		}
		if response.Fetch.Offset != uint64(len(got)) {
			t.Fatalf("thread/read fetch offset = %d, want %d", response.Fetch.Offset, len(got))
		}
		got = append(got, fragment...)
		fetchCursor = response.Fetch.FetchCursor
	}
	return got
}

// A truncated item in a cold replacement read is fetchable with the workspace
// ref alone. Clear keeps the client's ref while the replacement session takes a
// new id, and a fetch cursor binds the ref the client requested, so the client
// spends this cursor with the ref it read with and no threadId. The cursor was
// minted from the replacement journal, so the fetch must open that journal
// rather than the one the ref alone names.
func TestColdReplacementTruncatedItemFetchesWithWorkspaceRefAlone(t *testing.T) {
	operations, ref, item := coldReplacementTruncatedRead(t)
	requireFetchedReplacementItem(t, operations, ref, item.FetchCursor)
}

// A controller forwards a ref-only fetch for a truncated item from a cold
// replacement window. The owning hub resolves its own journal from the
// workspace ref, which is the pre-Clear journal, so the forwarded reread has
// to name the replacement the cursor was minted from.
func TestColdPeerTruncatedItemFetchWithWorkspaceRef(t *testing.T) {
	peerCfg, peerSources := coldReplacementTruncatedFixture(t)
	controller, _ := coldPeerController(t, peerCfg, peerSources)

	ref := "peer:" + coldPreClearThreadID
	read := coldWindowedTruncatedItem(t, controller, ref, coldReplacementThreadID)
	item := truncatedItemWithCursor(t, read)
	requireFetchedReplacementItem(t, controller, ref, item.FetchCursor)
}

// localDaemonCompatOperations builds hub operations backed by an old daemon
// that does not advertise window reads. Its single live entry is the
// replacement journal under the pre-Clear workspace ref, and register installs
// the daemon's RPC handlers.
func localDaemonCompatOperations(t *testing.T, capabilities appwire.ThreadCapabilities, register func(*appserver.Server)) (*sessionOperations, string) {
	t.Helper()
	daemon := appserver.NewServer(appserver.ServerConfig{ServerName: "old-daemon", SourceID: "local"})
	register(daemon)
	daemonHTTP := httptest.NewServer(http.HandlerFunc(daemon.ServeWebSocket))
	t.Cleanup(daemonHTTP.Close)
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{{
			Entry: rendezvous.Entry{
				Protocol: appwire.ProtocolVersion, Endpoint: "ws" + strings.TrimPrefix(daemonHTTP.URL, "http"),
				SourceID: "local", ThreadID: coldReplacementThreadID, SessionID: coldReplacementThreadID,
				WorkspaceRef: "local:" + coldPreClearThreadID,
			},
			CapabilitiesKnown: true,
			Capabilities:      capabilities,
		}}
	}, http.DefaultClient)
	sources := appsource.NewRegistry()
	sources.Add(source)
	cfg := hubcore.WebConfig{HubStateRoot: t.TempDir(), Past: hubcore.NewPastIndex("")}
	server := appserver.NewServer(appserver.ServerConfig{ServerName: "hub", Version: "test", SourceID: "local"})
	operations := &sessionOperations{
		cfg: cfg, sources: sources,
		server: server, relays: newHubRelay(server, cfg, sources),
	}
	appserver.HandleTyped(server.Router(), appwire.MethodThreadRead, operations.Read)
	return operations, "local:" + coldPreClearThreadID
}

type hubCompatReplacementState struct {
	readCalls    atomic.Int64
	readThreadID atomic.Value
}

// hubCompatReplacementFixture serves the cleared pair from an old daemon that
// does not advertise window reads. Like a v0.3.30 daemon after an identity
// swap, it resolves its stable workspace ref to the replacement session, so
// tests assert the exact threadId the hub sends on compatibility rereads.
func hubCompatReplacementFixture(t *testing.T) (*sessionOperations, string, *hubCompatReplacementState) {
	t.Helper()
	replacementPosition := appwire.ThreadItemPosition{Entry: 1}
	replacementTurn := appwire.Turn{
		ID: "turn_replacement", Status: appwire.TurnStatusCompleted, ItemsView: appwire.TurnItemsViewFull,
		Items: []appwire.ThreadItem{{
			ID: "replacement-message", Type: "agentMessage", TurnID: "turn_replacement",
			TranscriptKey: "replacement-message", Text: coldReplacementWithheldItem,
			Position: &replacementPosition, Version: 1,
		}},
	}
	state := &hubCompatReplacementState{}
	operations, ref := localDaemonCompatOperations(t, appwire.ThreadCapabilities{}, func(daemon *appserver.Server) {
		appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
			state.readCalls.Add(1)
			state.readThreadID.Store(strings.TrimSpace(params.ThreadID))
			if params.TurnWindow != nil {
				return appwire.ThreadReadResponse{}, appwire.InvalidParams("older daemon rejected window fields")
			}
			return appwire.ThreadReadResponse{
				Thread: appwire.Thread{
					ID: coldReplacementThreadID, SessionID: coldReplacementThreadID,
					Evener: appwire.EvenerThread{Ref: params.Ref}, Turns: []appwire.Turn{replacementTurn},
				},
				Snapshot: &appwire.SnapshotIdentity{Incarnation: "replacement-incarnation", Length: 1},
			}, nil
		})
	})
	return operations, ref, state
}

// A windowed hub-compat read of the replacement journal truncates an item and
// mints a fetch cursor whose journal is the threadId the request named. A
// client spends that cursor with the workspace ref alone; the hub-compat fetch
// must reread the source naming that journal as ThreadID.
func TestHubCompatTruncatedItemFetchReadsTheNamedReplacementJournal(t *testing.T) {
	operations, ref, state := hubCompatReplacementFixture(t)
	client := newCompatAppWireClient(t, operations)
	read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{
		Ref: ref, ThreadID: coldReplacementThreadID, IncludeTurns: true, ItemLimit: 1,
		TurnWindow: &appwire.ThreadTurnWindow{Latest: 1}, ItemTypes: []string{"agentMessage"}, MessageBytes: 64,
	})
	if err != nil {
		t.Fatalf("windowed hub-compat read: %v", err)
	}
	if read.Thread.ID != coldReplacementThreadID {
		t.Fatalf("hub-compat read served %q, want the replacement session %q", read.Thread.ID, coldReplacementThreadID)
	}
	item := truncatedItemWithCursor(t, read)
	readsBefore := state.readCalls.Load()
	requireFetchedReplacementItemBytes(t, fetchThreadReadItemBytes(t, client, ref, item.FetchCursor))
	if state.readCalls.Load() == readsBefore {
		t.Fatal("hub-compat fetch did not reread the source")
	}
	if got, _ := state.readThreadID.Load().(string); got != coldReplacementThreadID {
		t.Fatalf("compatibility reread ThreadID = %q, want %q", got, coldReplacementThreadID)
	}
	requireRetainedJournal(t, operations, ref, item.FetchCursor, coldReplacementThreadID)
}

// An evicted hub-compat token can no longer name the journal the cursor was
// minted from, so the fetch rejects it before spending source RPCs on that
// lookup.
func TestHubCompatEvictedTokenReturnsStaleBeforeSourceCalls(t *testing.T) {
	operations, ref, state := hubCompatReplacementFixture(t)
	client := newCompatAppWireClient(t, operations)
	read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{
		Ref: ref, ThreadID: coldReplacementThreadID, IncludeTurns: true, ItemLimit: 1,
		TurnWindow: &appwire.ThreadTurnWindow{Latest: 1}, ItemTypes: []string{"agentMessage"}, MessageBytes: 64,
	})
	if err != nil {
		t.Fatalf("windowed hub-compat read: %v", err)
	}
	item := truncatedItemWithCursor(t, read)
	requireRetainedJournal(t, operations, ref, item.FetchCursor, coldReplacementThreadID)
	store := operations.canonicalItemStore()
	store.mu.Lock()
	limit := store.maxBytes
	store.maxBytes = 0
	store.mu.Unlock()
	store.put("evict", []byte("x"))
	store.mu.Lock()
	store.maxBytes = limit
	store.mu.Unlock()
	if _, ok := retainedJournalForFetchCursor(t, operations, ref, item.FetchCursor); ok {
		t.Fatal("evicted fetch token is still retained")
	}
	readsBefore := state.readCalls.Load()
	_, err = client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref, FetchCursor: item.FetchCursor})
	wire := requireWireError(t, err, appwire.CodeInvalidParams)
	data, ok := appwire.DecodedErrorData(wire.Data)
	if !ok || data.EvenerErrorInfo != appwire.ErrorTranscriptItemCursorStale {
		t.Fatalf("fetch with evicted token error data = %#v, want stale cursor", wire.Data)
	}
	if got := state.readCalls.Load() - readsBefore; got != 0 {
		t.Fatalf("evicted-token fetch made %d source reads, want 0", got)
	}
}

type hubCompatPageBeforeState struct {
	arrived          atomic.Bool
	readCalls        atomic.Int64
	readThreadID     atomic.Value
	recoveryCalls    atomic.Int64
	recoveryThreadID atomic.Value
}

// hubCompatPageBeforeReplacementFixture serves an old daemon that advertises
// PageBefore but not window reads. Like a v0.3.30 daemon after an identity
// swap, it resolves its stable workspace ref to the replacement session. Its
// newest page initially holds the target turn beside newer turns; after a new
// arrival moves the target off that page, only a Before recovery page can
// reach it.
func hubCompatPageBeforeReplacementFixture(t *testing.T) (*sessionOperations, string, *hubCompatPageBeforeState) {
	t.Helper()
	targetPosition := appwire.ThreadItemPosition{Entry: 1}
	newerPosition := appwire.ThreadItemPosition{Entry: 2}
	newestPosition := appwire.ThreadItemPosition{Entry: 3}
	targetPageTurn := appwire.Turn{
		ID: "turn_target", Status: appwire.TurnStatusCompleted, ItemsView: appwire.TurnItemsViewFragment,
		Items: []appwire.ThreadItem{{
			ID: "target-message", Type: "agentMessage", TurnID: "turn_target",
			TranscriptKey: "target-message", Text: coldReplacementWithheldItem,
			Position: &targetPosition, Version: 1,
		}},
	}
	newerTurn := appwire.Turn{
		ID: "turn_newer", Status: appwire.TurnStatusCompleted, ItemsView: appwire.TurnItemsViewFull,
		Items: []appwire.ThreadItem{{
			ID: "newer-message", Type: "agentMessage", TurnID: "turn_newer",
			TranscriptKey: "newer-message", Text: "newer answer",
			Position: &newerPosition, Version: 1,
		}},
	}
	newestTurn := appwire.Turn{
		ID: "turn_newest", Status: appwire.TurnStatusCompleted, ItemsView: appwire.TurnItemsViewFull,
		Items: []appwire.ThreadItem{{
			ID: "newest-message", Type: "agentMessage", TurnID: "turn_newest",
			TranscriptKey: "newest-message", Text: "newest answer",
			Position: &newestPosition, Version: 1,
		}},
	}
	state := &hubCompatPageBeforeState{}
	operations, ref := localDaemonCompatOperations(t, appwire.ThreadCapabilities{PageBefore: true}, func(daemon *appserver.Server) {
		appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
			state.readCalls.Add(1)
			state.readThreadID.Store(strings.TrimSpace(params.ThreadID))
			if params.TurnWindow != nil {
				return appwire.ThreadReadResponse{}, appwire.InvalidParams("older daemon rejected window fields")
			}
			turns := []appwire.Turn{newerTurn}
			length := int64(2)
			if state.arrived.Load() {
				turns = []appwire.Turn{newerTurn, newestTurn}
				length = 3
			}
			return appwire.ThreadReadResponse{
				Thread: appwire.Thread{
					ID: coldReplacementThreadID, SessionID: coldReplacementThreadID,
					Evener: appwire.EvenerThread{Ref: params.Ref}, Turns: turns,
				},
				OlderCursor: "replacement-page-1-older",
				Snapshot:    &appwire.SnapshotIdentity{Incarnation: "replacement-incarnation", Length: length},
			}, nil
		})
		appserver.HandleTyped(daemon.Router(), appwire.MethodThreadTurnsList, func(_ context.Context, params appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
			if params.Before != nil {
				state.recoveryCalls.Add(1)
				state.recoveryThreadID.Store(strings.TrimSpace(params.ThreadID))
			}
			if params.Before != nil {
				if *params.Before != newerPosition {
					return appwire.ThreadTurnsListResponse{}, appwire.InvalidParams("recovery page requested a different boundary")
				}
				return appwire.ThreadTurnsListResponse{
					Data:     []appwire.Turn{targetPageTurn},
					Snapshot: &appwire.SnapshotIdentity{Incarnation: "replacement-incarnation", Length: 2},
				}, nil
			}
			if params.Cursor != "replacement-page-1-older" {
				return appwire.ThreadTurnsListResponse{}, appwire.InvalidParams("older daemon rejected continuation cursor")
			}
			return appwire.ThreadTurnsListResponse{
				Data:     []appwire.Turn{targetPageTurn},
				Snapshot: &appwire.SnapshotIdentity{Incarnation: "replacement-incarnation", Length: 2},
			}, nil
		})
	})
	return operations, ref, state
}

// A truncated item from the older replacement page needs the Before recovery
// path to fetch after newer arrivals push it out of the legacy read page. Both
// the compatibility reread and that recovery page must name the journal the
// cursor recorded.
func TestHubCompatPageBeforeRecoveryReadsTheNamedReplacementJournal(t *testing.T) {
	operations, ref, state := hubCompatPageBeforeReplacementFixture(t)
	client := newCompatAppWireClient(t, operations)
	read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{
		Ref: ref, ThreadID: coldReplacementThreadID, IncludeTurns: true, ItemLimit: 10,
		TurnWindow: &appwire.ThreadTurnWindow{Latest: 2}, ItemTypes: []string{"agentMessage"}, MessageBytes: 64,
	})
	if err != nil {
		t.Fatalf("windowed hub-compat read: %v", err)
	}
	if read.Thread.ID != coldReplacementThreadID {
		t.Fatalf("hub-compat read served %q, want the replacement session %q", read.Thread.ID, coldReplacementThreadID)
	}
	item := truncatedItemWithCursor(t, read)
	state.arrived.Store(true)
	readsBefore := state.readCalls.Load()
	requireFetchedReplacementItemBytes(t, fetchThreadReadItemBytes(t, client, ref, item.FetchCursor))
	if state.recoveryCalls.Load() != 1 {
		t.Fatalf("Before recovery calls = %d, want 1", state.recoveryCalls.Load())
	}
	if got, _ := state.recoveryThreadID.Load().(string); got != coldReplacementThreadID {
		t.Fatalf("recovery journal = %q, want %q", got, coldReplacementThreadID)
	}
	if state.readCalls.Load() == readsBefore {
		t.Fatal("compatibility fetch did not reread the source")
	}
	if got, _ := state.readThreadID.Load().(string); got != coldReplacementThreadID {
		t.Fatalf("compatibility reread ThreadID = %q, want %q", got, coldReplacementThreadID)
	}
}

// A forwarded window from a connected hub whose response carries no window
// metadata is packed by the controller and mints RemoteSource fetch cursors.
// Its retained entry must record the replacement threadId the request named so
// that a ref-only fetch asks the peer for the replacement journal instead of
// letting the workspace ref resolve the pre-Clear journal.
func TestGenericForwardedWindowRetainsTheNamedReplacementJournal(t *testing.T) {
	replacementPosition := appwire.ThreadItemPosition{Entry: 2}
	preClearPosition := appwire.ThreadItemPosition{Entry: 2}
	replacementTurns := []appwire.Turn{{
		ID: "turn_replacement", Status: appwire.TurnStatusCompleted, ItemsView: appwire.TurnItemsViewFull,
		Items: []appwire.ThreadItem{{
			ID: "replacement-message", Type: "agentMessage", TurnID: "turn_replacement",
			TranscriptKey: "replacement-message", Text: coldReplacementWithheldItem,
			Position: &replacementPosition, Version: 1,
		}},
	}}
	preClearTurns := []appwire.Turn{{
		ID: "turn_pre_clear", Status: appwire.TurnStatusCompleted, ItemsView: appwire.TurnItemsViewFull,
		Items: []appwire.ThreadItem{{
			ID: "pre-clear-message", Type: "agentMessage", TurnID: "turn_pre_clear",
			TranscriptKey: "pre-clear-message", Text: "pre-clear answer",
			Position: &preClearPosition, Version: 1,
		}},
	}}
	remote, _ := newScriptedRemoteHub(t, func(method string, raw json.RawMessage) any {
		switch method {
		case appwire.MethodInitialize:
			return appwire.InitializeResponse{ProtocolVersion: appwire.ProtocolVersion, SourceID: "local"}
		case appwire.MethodThreadList:
			return appwire.ThreadListResponse{Data: []appwire.Thread{{
				ID: coldPreClearThreadID, Source: "local",
				Evener: appwire.EvenerThread{
					Ref:          "local:" + coldPreClearThreadID,
					Capabilities: appwire.ThreadCapabilities{WindowRead: true},
				},
			}}}
		case appwire.MethodThreadRead:
			var params appwire.ThreadReadParams
			if err := json.Unmarshal(raw, &params); err != nil {
				t.Fatal(err)
			}
			turns := preClearTurns
			if strings.TrimSpace(params.ThreadID) == coldReplacementThreadID {
				turns = replacementTurns
			}
			return appwire.ThreadReadResponse{Thread: appwire.Thread{
				ID: coldPreClearThreadID, Source: "local",
				Evener: appwire.EvenerThread{Ref: "local:" + coldPreClearThreadID}, Turns: turns,
			}}
		default:
			return appwire.EmptyResponse{}
		}
	})
	source := appsource.NewRemoteHubSource("host-b", nil, func(context.Context, string) (*appwire.Client, error) { return remote, nil })
	sources := appsource.NewRegistry()
	sources.Add(source)
	cfg := hubcore.WebConfig{HubStateRoot: t.TempDir(), Past: hubcore.NewPastIndex("")}
	server := appserver.NewServer(appserver.ServerConfig{ServerName: "hub", Version: "test", SourceID: "local"})
	operations := &sessionOperations{cfg: cfg, sources: sources, relays: newHubRelay(server, cfg, sources), server: server}
	ref := "host-b:" + coldPreClearThreadID
	read, err := operations.read(t.Context(), appwire.ThreadReadParams{
		Ref: ref, ThreadID: coldReplacementThreadID, IncludeTurns: true, ItemLimit: 1,
		TurnWindow: &appwire.ThreadTurnWindow{Latest: 1}, ItemTypes: []string{"agentMessage"}, MessageBytes: 64,
	}, false)
	if err != nil {
		t.Fatalf("forwarded window read: %v", err)
	}
	item := truncatedItemWithCursor(t, read)
	requireFetchedReplacementItem(t, operations, ref, item.FetchCursor)
	requireRetainedJournal(t, operations, ref, item.FetchCursor, coldReplacementThreadID)
}

// coldPeerController starts a peer hub over the fixture's journals and returns a
// controller whose only source is a remote connection to that hub.
func coldPeerController(t *testing.T, peerCfg hubcore.WebConfig, peerSources *appsource.Registry) (*sessionOperations, *appsource.RemoteHubSource) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	peerHub := newHubAppServer(peerCfg, peerSources)
	t.Cleanup(cancel)
	t.Cleanup(func() { peerHub.Shutdown(ctx) })
	peerTransport, err := peerHub.NewInProcessTransport(ctx)
	if err != nil {
		t.Fatal(err)
	}
	peerClient := appwire.NewClient(peerTransport)
	peerClient.Start(ctx)
	t.Cleanup(func() { peerClient.Close() })
	if _, err := peerClient.Initialize(ctx, appwire.InitializeParams{}); err != nil {
		t.Fatal(err)
	}
	peerSource := appsource.NewRemoteHubSource("peer", nil, func(context.Context, string) (*appwire.Client, error) {
		return peerClient, nil
	})
	controllerSources := appsource.NewRegistry()
	controllerSources.Add(peerSource)
	controllerCfg := hubcore.WebConfig{}
	controllerHub := newHubAppServer(controllerCfg, controllerSources)
	t.Cleanup(func() { controllerHub.Shutdown(ctx) })
	controller := &sessionOperations{
		cfg: controllerCfg, sources: controllerSources,
		server: controllerHub, relays: newHubRelay(controllerHub, controllerCfg, controllerSources),
	}
	return controller, peerSource
}

// coldContinuationFixture seeds the cleared pair with journals long enough that
// one windowed page withholds turns and truncates the items it does serve.
func coldContinuationFixture(t *testing.T) (hubcore.WebConfig, *appsource.Registry) {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-cleared-0000000000")
	now := time.Unix(1700000000, 0).UTC()
	for _, journal := range []struct{ id, marker string }{
		{coldPreClearThreadID, coldPreClearMarker},
		{coldReplacementThreadID, coldReplacementMarker},
	} {
		turnText := func(size int) string { return journal.marker + strings.Repeat("y", size) }
		turns := []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User(turnText(4096)))}
		for range 18 {
			turns = append(turns,
				schema.NewTurn(schema.TurnUserInput, llm.User(turnText(4096))),
				schema.NewTurn(schema.TurnAssistant, llm.Assistant(turnText(4096))),
			)
		}
		turns = append(turns, schema.NewTurn(schema.TurnAssistant, llm.Assistant(turnText(4096))))
		seedPastJournal(t, stateDir, journal.id, "", schema.SessionMeta{
			ProfileID: "openai", Model: "gpt-5", TurnCount: len(turns),
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/tmp/project"}, CreatedAt: now, UpdatedAt: now,
		}, turns...)
	}
	sources := appsource.NewRegistry()
	sources.Add(appsource.NewLocalDaemonSource(appwire.LocalSourceID, func() []rendezvous.Entry { return nil }, nil))
	return hubcore.WebConfig{Past: newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))}, sources
}

// A forwarded turns continuation names no journal of its own, so the journal it
// retains is the threadId the client sent — and none when it sent none. With
// none, the peer resolves the requested ref itself, and a cleared workspace ref
// resolves to its live replacement, so recording the ref's own pre-Clear
// session would send an explicit threadId the peer's daemon cannot follow.
func TestPeerTurnsContinuationRetainsOnlyTheNamedThread(t *testing.T) {
	cfg, sources := coldContinuationFixture(t)
	controller, peerSource := coldPeerController(t, cfg, sources)
	ref := "peer:" + coldPreClearThreadID
	for _, tc := range []struct {
		name     string
		threadID string
		marker   string
	}{
		{name: "ref only", marker: coldPreClearMarker},
		{name: "named replacement", threadID: coldReplacementThreadID, marker: coldReplacementMarker},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page, err := continueLiveTranscriptWindowOwned(t.Context(), peerSource, appwire.ThreadTurnsListParams{
				Ref: ref, ThreadID: tc.threadID,
				TurnWindow:        &appwire.ThreadTurnWindow{Latest: 19},
				WindowBudgetBytes: 16 << 10,
				MessageBytes:      64,
			}, controller)
			if err != nil {
				t.Fatalf("forwarded turns continuation: %v", err)
			}
			if page.Window == nil {
				t.Fatal("continuation page carries no window")
			}
			item := truncatedItemWithCursor(t, appwire.ThreadReadResponse{Thread: appwire.Thread{Turns: page.Data}})
			requireRetainedJournal(t, controller, ref, item.FetchCursor, tc.threadID)
			restored := fetchedThreadItem(t, controller, ref, item.FetchCursor)
			if !strings.Contains(restored.Text, tc.marker) {
				t.Fatalf("fetched item text = %q, want the %s journal's turn", restored.Text, tc.marker)
			}
		})
	}
}

// A live window continuation packs through the generic continuation path and
// must retain the threadId the request named, so a later fetch opens that
// journal rather than re-resolving the ref alone.
func TestLiveWindowContinuationRetainsTheNamedThread(t *testing.T) {
	turns := movingWindowTestTurnsWith("agentMessage", 4_600)
	operations, _ := newMovingWindowOperations(t, turns)
	params := appwire.ThreadTurnsListParams{
		Ref: "local:moving", ThreadID: coldReplacementThreadID,
		TurnWindow:        &appwire.ThreadTurnWindow{Latest: 4},
		WindowBudgetBytes: 1,
		MessageBytes:      4096,
	}
	first, err := operations.turns(t.Context(), params)
	if err != nil {
		t.Fatalf("initial live window: %v", err)
	}
	if first.Window == nil || first.Window.ContinuationCursor == "" {
		t.Fatalf("initial live window = %+v, want a continuation cursor", first.Window)
	}
	params.Cursor = first.Window.ContinuationCursor
	continued, err := operations.turns(t.Context(), params)
	if err != nil {
		t.Fatalf("continued live window: %v", err)
	}
	item := truncatedItemWithCursor(t, appwire.ThreadReadResponse{Thread: appwire.Thread{Turns: continued.Data}})
	requireRetainedJournal(t, operations, params.Ref, item.FetchCursor, coldReplacementThreadID)
}

// A ref-only forwarded window keeps its fetch ref-only. The peer resolves the
// requested ref itself, so naming the response's thread would pin a live
// replacement to the session it superseded and send an explicit threadId the
// peer's daemon cannot follow after a Clear.
func TestColdPeerRefOnlyWindowKeepsTheFetchRefOnly(t *testing.T) {
	peerCfg, peerSources := coldContinuationFixture(t)
	controller, _ := coldPeerController(t, peerCfg, peerSources)
	ref := "peer:" + coldPreClearThreadID
	read, err := controller.read(t.Context(), appwire.ThreadReadParams{
		Ref: ref, IncludeTurns: true, ItemLimit: 40,
		TurnWindow: &appwire.ThreadTurnWindow{Latest: 19}, ItemTypes: []string{"agentMessage"}, MessageBytes: 64,
	}, false)
	if err != nil {
		t.Fatalf("ref-only forwarded read: %v", err)
	}
	item := truncatedItemWithCursor(t, read)
	requireRetainedJournal(t, controller, ref, item.FetchCursor, "")
	restored := fetchedThreadItem(t, controller, ref, item.FetchCursor)
	if !strings.Contains(restored.Text, coldPreClearMarker) {
		t.Fatalf("fetched item text = %q, want the pre-Clear journal's turn", restored.Text)
	}
}

// A cursor minted from one journal is still refused when the fetch opens
// another: the retained target names the journal, and the cursor's source
// incarnation must be that journal's, so the fix does not trade the stale
// check away for the target it added.
func TestSavedItemFetchRejectsCursorFromAnotherJournal(t *testing.T) {
	operations, ref, item := coldReplacementTruncatedRead(t)
	cursor, identity, err := appitempaging.DecodeFetchCursorForRef(item.FetchCursor, ref)
	if err != nil {
		t.Fatalf("decode minted fetch cursor: %v", err)
	}
	_, err = fetchSavedTranscriptItem(t.Context(), operations.cfg, ref, coldPreClearThreadID, identity, cursor)
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) {
		t.Fatalf("fetch against the pre-Clear journal: error = %T %v, want a stale cursor", err, err)
	}
	if data, ok := wireErr.Data.(appwire.ErrorData); !ok || data.EvenerErrorInfo != appwire.ErrorTranscriptItemCursorStale {
		t.Fatalf("fetch against the pre-Clear journal: error data = %#v, want stale cursor", wireErr.Data)
	}
}

// A live read that names the replacement merges the replacement's journal, not
// the one the ref alone names. The live window keeps its own turns, so neither
// side of a disagreeing ref and threadId is dropped: the merged thread holds
// the live turns and the named journal's identity and metadata.
func TestMergePastThreadForReadUsesTheNamedReplacement(t *testing.T) {
	cfg, _ := coldReplacementFixture(t)
	params := appwire.ThreadReadParams{Ref: "local:" + coldPreClearThreadID, ThreadID: coldReplacementThreadID}

	t.Run("live window kept", func(t *testing.T) {
		merged, err := mergePastThreadForRead(t.Context(), cfg, params, appwire.Thread{
			ID: coldReplacementThreadID, SessionID: coldReplacementThreadID,
			Turns: []appwire.Turn{{ID: "turn_live", ItemsView: "full"}},
		}, false)
		if err != nil {
			t.Fatalf("merge live window: %v", err)
		}
		if len(merged.Turns) != 1 || merged.Turns[0].ID != "turn_live" {
			t.Fatalf("merged turns = %+v, want the live window's own turn", merged.Turns)
		}
		if want := "local:" + coldReplacementThreadID; merged.Evener.Ref != want {
			t.Fatalf("merged ref = %q, want the named journal's %q", merged.Evener.Ref, want)
		}
	})

	t.Run("empty live window filled", func(t *testing.T) {
		merged, err := mergePastThreadForRead(t.Context(), cfg, params, appwire.Thread{
			ID: coldReplacementThreadID, SessionID: coldReplacementThreadID,
		}, true)
		if err != nil {
			t.Fatalf("merge saved turns: %v", err)
		}
		texts := itemTexts(merged.Turns)
		if !slices.Contains(texts, "replacement answer") || slices.Contains(texts, "pre-clear answer") {
			t.Fatalf("merged turns = %q, want only the named journal's answer", texts)
		}
	})
}

// A non-windowed thread/read owes the client an older cursor too. A client
// spends it with the workspace ref and replacement threadId it read with, so
// the minted cursor and its validation must name the same journal: the second
// page arrives, older than the first, instead of a stale rejection.
func TestColdThreadReadOlderCursorContinuesAfterClear(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-cleared-0000000000")
	seedPastAnswerJournal(t, stateDir, coldPreClearThreadID, "pre-clear answer")
	now := time.Unix(1700000000, 0).UTC()
	replacementTurns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("EARLY_MARKER "+strings.Repeat("x", 4096))),
	}
	for range 6 {
		replacementTurns = append(replacementTurns,
			schema.NewTurn(schema.TurnUserInput, llm.User(strings.Repeat("x", 4096))),
			schema.NewTurn(schema.TurnAssistant, llm.Assistant(strings.Repeat("y", 4096))),
		)
	}
	seedPastJournal(t, stateDir, coldReplacementThreadID, "", schema.SessionMeta{
		ProfileID: "openai", Model: "gpt-5", TurnCount: len(replacementTurns),
		EnvInfo: schema.EnvironmentInfo{WorkingDir: "/tmp/project"}, CreatedAt: now, UpdatedAt: now,
	}, replacementTurns...)
	sources := appsource.NewRegistry()
	sources.Add(appsource.NewLocalDaemonSource(appwire.LocalSourceID, func() []rendezvous.Entry { return nil }, nil))
	cfg := hubcore.WebConfig{Past: newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))}

	read := dispatchColdThreadRead(t, cfg, sources, appwire.ThreadReadParams{
		Ref: "local:" + coldPreClearThreadID, ThreadID: coldReplacementThreadID,
		IncludeTurns: true, ItemLimit: 4,
	})
	if read.Thread.ID != coldReplacementThreadID {
		t.Fatalf("cold read served %q, want the replacement session %q", read.Thread.ID, coldReplacementThreadID)
	}
	if read.OlderCursor == "" {
		t.Fatal("a page short of the whole journal carries no older cursor")
	}
	firstPositions := savedItemPositions(read.Thread)
	if len(firstPositions) == 0 {
		t.Fatalf("first page carries no positioned items: %+v", read.Thread.Turns)
	}

	older := dispatchColdRPC[appwire.ThreadTurnsListResponse](t, cfg, sources, appwire.MethodThreadTurnsList, appwire.ThreadTurnsListParams{
		Ref: "local:" + coldPreClearThreadID, ThreadID: coldReplacementThreadID,
		ItemLimit: 4, Cursor: read.OlderCursor,
	})
	var olderPositions []appwire.ThreadItemPosition
	for _, turn := range older.Data {
		for _, item := range turn.Items {
			if item.Position != nil {
				olderPositions = append(olderPositions, *item.Position)
			}
		}
	}
	if len(olderPositions) == 0 {
		t.Fatalf("older page carries no positioned items: %+v", older.Data)
	}
	if newest := slices.MaxFunc(olderPositions, appitempaging.ComparePosition); appitempaging.ComparePosition(newest, slices.MinFunc(firstPositions, appitempaging.ComparePosition)) >= 0 {
		t.Fatalf("older page position %+v is not before the first page's oldest %+v", newest, slices.MinFunc(firstPositions, appitempaging.ComparePosition))
	}
	if texts := itemTexts(older.Data); slices.Contains(texts, "pre-clear answer") {
		t.Fatalf("older page = %q, want the replacement journal's turns", texts)
	}
}

// A subscribed cold read leaves a membership behind that the client withdraws
// with the pair it read with: the workspace ref alone, which is the view and
// subscription key the client keeps across a Clear. The membership must be
// the one that read established, so the ref-only unsubscribe drops it rather
// than leaving the replacement registered until the connection closes.
func TestColdSavedSubscriptionRefOnlyUnsubscribeWithdrawsMembership(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cfg, sources := coldReplacementFixture(t)
	server := newHubAppServer(cfg, sources)
	wire := httptest.NewServer(http.HandlerFunc(server.ServeWebSocket))
	defer wire.Close()
	client := dialHubRPC(t, wire)
	defer client.Close()
	if _, err := client.Initialize(ctx, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
		t.Fatal(err)
	}

	read, err := client.ThreadRead(ctx, appwire.ThreadReadParams{
		Ref: "local:" + coldPreClearThreadID, ThreadID: coldReplacementThreadID,
		IncludeTurns: true, Subscribe: true,
	})
	if err != nil {
		t.Fatalf("subscribed cold read: %v", err)
	}
	if read.Thread.ID != coldReplacementThreadID {
		t.Fatalf("subscribed cold read served %q, want the replacement session %q", read.Thread.ID, coldReplacementThreadID)
	}
	membership := "local:" + coldReplacementThreadID
	if got := server.SubscriberCount(membership); got != 1 {
		t.Fatalf("subscribers for the replacement after the read = %d, want 1", got)
	}

	if _, err := client.ThreadUnsubscribe(ctx, appwire.ThreadUnsubscribeParams{Ref: "local:" + coldPreClearThreadID}); err != nil {
		t.Fatalf("ref-only unsubscribe: %v", err)
	}
	if got := server.SubscriberCount(membership); got != 0 {
		t.Fatalf("subscribers for the replacement after the ref-only unsubscribe = %d, want 0", got)
	}
}

// A controller forwards its client's workspace ref beside the replacement
// threadId, and the owning hub serves the saved journal and admits the
// subscription under the ref the request forwarded. The client withdraws with
// the workspace ref it kept across the Clear, so the controller's teardown has
// to name that same forwarded ref: the owning hub's subscription for the
// journal is then released rather than held until the shared connection closes.
func TestColdPeerSubscriptionRefOnlyUnsubscribeClearsOwningHub(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	peerCfg, peerSources := coldReplacementFixture(t)
	peerHub := newHubAppServer(peerCfg, peerSources)
	defer peerHub.Shutdown(ctx)
	peerTransport, err := peerHub.NewInProcessTransport(ctx)
	if err != nil {
		t.Fatal(err)
	}
	peerClient := appwire.NewClient(peerTransport)
	peerClient.Start(ctx)
	defer peerClient.Close()
	if _, err := peerClient.Initialize(ctx, appwire.InitializeParams{}); err != nil {
		t.Fatal(err)
	}

	peerSource := appsource.NewRemoteHubSource("peer", nil, func(context.Context, string) (*appwire.Client, error) {
		return peerClient, nil
	})
	controllerSources := appsource.NewRegistry()
	controllerSources.Add(peerSource)
	controllerHub := newHubAppServer(hubcore.WebConfig{}, controllerSources)
	defer controllerHub.Shutdown(ctx)
	controllerTransport, err := controllerHub.NewInProcessTransport(ctx)
	if err != nil {
		t.Fatal(err)
	}
	controllerClient := appwire.NewClient(controllerTransport)
	controllerClient.Start(ctx)
	defer controllerClient.Close()
	if _, err := controllerClient.Initialize(ctx, appwire.InitializeParams{}); err != nil {
		t.Fatal(err)
	}

	controllerRef := "peer:" + coldPreClearThreadID
	read, err := controllerClient.ThreadRead(ctx, appwire.ThreadReadParams{
		Ref: controllerRef, ThreadID: coldReplacementThreadID, IncludeTurns: true, Subscribe: true,
	})
	if err != nil {
		t.Fatalf("controller subscribed cold read: %v", err)
	}
	if read.Thread.ID != coldReplacementThreadID {
		t.Fatalf("controller cold read served %q, want the replacement session %q", read.Thread.ID, coldReplacementThreadID)
	}
	membership := "local:" + coldReplacementThreadID
	if got := peerHub.SubscriberCount(membership); got != 1 {
		t.Fatalf("owning hub subscribers for the replacement after the read = %d, want 1", got)
	}

	if _, err := controllerClient.ThreadUnsubscribe(ctx, appwire.ThreadUnsubscribeParams{Ref: controllerRef}); err != nil {
		t.Fatalf("controller ref-only unsubscribe: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		got := peerHub.SubscriberCount(membership)
		if got == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("owning hub subscribers for the replacement after the controller's ref-only unsubscribe = %d, want 0", got)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// slowRecvTransport answers frames late while it is slow, so a caller can give
// up while the owning hub is still answering its subscribe.
type slowRecvTransport struct {
	appwire.Transport
	slow  atomic.Bool
	delay time.Duration
}

func (t *slowRecvTransport) Recv(ctx context.Context) (appwire.Message, error) {
	message, err := t.Transport.Recv(ctx)
	if err == nil && t.slow.Load() {
		time.Sleep(t.delay)
	}
	return message, err
}

// awaitSubscriberCount waits for one thread's subscriber count on a hub to reach
// want.
func awaitSubscriberCount(t *testing.T, hub *appserver.Server, threadRef string, want int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		got := hub.SubscriberCount(threadRef)
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("subscribers for %s = %d, want %d", threadRef, got, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A caller that gives up while the owning hub is still answering a saved
// subscribe leaves the same membership behind, and the canceled attach's
// cleanup has to release it by the ref that hub admitted — the forwarded
// workspace ref — not by the journal ref its answer names.
func TestColdCanceledPeerSubscribeReleasesOwningHub(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	peerCfg, peerSources := coldReplacementFixture(t)
	peerHub := newHubAppServer(peerCfg, peerSources)
	defer peerHub.Shutdown(ctx)
	peerTransport, err := peerHub.NewInProcessTransport(ctx)
	if err != nil {
		t.Fatal(err)
	}
	slow := &slowRecvTransport{Transport: peerTransport, delay: 300 * time.Millisecond}
	peerClient := appwire.NewClient(slow)
	peerClient.Start(ctx)
	defer peerClient.Close()
	if _, err := peerClient.Initialize(ctx, appwire.InitializeParams{}); err != nil {
		t.Fatal(err)
	}
	slow.slow.Store(true)

	source := appsource.NewRemoteHubSource("peer", nil, func(context.Context, string) (*appwire.Client, error) {
		return peerClient, nil
	})
	readCtx, abortRead := context.WithCancel(t.Context())
	subscribed := make(chan struct{})
	go func() {
		defer close(subscribed)
		_, _ = source.SubscribeThread(readCtx, appwire.ThreadReadParams{
			Ref: "peer:" + coldPreClearThreadID, ThreadID: coldReplacementThreadID, Subscribe: true,
		})
	}()

	membership := "local:" + coldReplacementThreadID
	awaitSubscriberCount(t, peerHub, membership, 1)
	abortRead()
	<-subscribed
	awaitSubscriberCount(t, peerHub, membership, 0)
}
