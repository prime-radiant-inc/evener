package hub

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/task"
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

// coldClearedConfig seeds a cleared session's projects root through seed and
// registers the retired local source that lists no live entry.
func coldClearedConfig(t *testing.T, seed func(stateDir string)) (hubcore.WebConfig, *appsource.Registry) {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-cleared-0000000000")
	seed(stateDir)
	sources := appsource.NewRegistry()
	sources.Add(appsource.NewLocalDaemonSource(appwire.LocalSourceID, func() []rendezvous.Entry { return nil }, nil))
	return hubcore.WebConfig{Past: newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))}, sources
}

// coldReplacementFixture is a cleared session: the pre-Clear journal and its
// replacement's journal are both saved, and the replacement's daemon has
// retired (the local source is registered and lists no live entry).
func coldReplacementFixture(t *testing.T) (hubcore.WebConfig, *appsource.Registry) {
	t.Helper()
	return coldClearedConfig(t, func(stateDir string) {
		seedPastAnswerJournal(t, stateDir, coldPreClearThreadID, "pre-clear answer")
		seedPastAnswerJournal(t, stateDir, coldReplacementThreadID, "replacement answer")
	})
}

// dispatchColdRPC sends one request through the hub's real router.
func dispatchColdRPC[T any](t *testing.T, cfg hubcore.WebConfig, sources *appsource.Registry, method string, params any) T {
	t.Helper()
	response, err := dispatchAppwire[T](t.Context(), t, newHubAppServer(cfg, sources).Router(), method, params)
	if err != nil {
		t.Fatalf("%s %+v: %v", method, params, err)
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
	cfg, sources := coldClearedConfig(t, func(stateDir string) {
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
	})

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
	return coldClearedConfig(t, func(stateDir string) {
		seedPastAnswerJournal(t, stateDir, coldPreClearThreadID, "pre-clear answer")
		now := time.Unix(1700000000, 0).UTC()
		seedPastJournal(t, stateDir, coldReplacementThreadID, "", schema.SessionMeta{
			ProfileID: "openai", Model: "gpt-5", TurnCount: 2,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/tmp/project"}, CreatedAt: now, UpdatedAt: now,
		},
			execution("turn_big", schema.NewTurn(schema.TurnAssistant, llm.Assistant(coldReplacementWithheldItem))),
			completedExecution("turn_big"),
		)
	})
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

func TestProjectManagerClearJournal(t *testing.T) {
	owner, ref, item := coldReplacementTruncatedRead(t)
	owner.server = appserver.NewServer(appserver.ServerConfig{})
	owner.relays = newHubRelay(owner.server, owner.cfg, owner.sources)
	source := managerProjectFixture(t, owner)
	global := appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true}
	project := global
	project.ProjectManager = true
	fetch := appwire.SessionOperationRequest{Fetch: &appwire.SessionFetchRequest{Ref: ref, FetchCursor: item.FetchCursor}}
	read := appwire.SessionOperationRequest{Read: &appwire.ThreadReadParams{Ref: ref}}
	turns := appwire.SessionOperationRequest{Turns: &appwire.ThreadTurnsListParams{Ref: ref}}
	requireRetainedJournal(t, owner, ref, item.FetchCursor, coldReplacementThreadID)
	source.mu.Lock()
	home := &source.inputs.Tree.Projects[0]
	home.Current = append(home.Current, hubcore.TreeNode{ID: coldPreClearThreadID, Kind: "session"})
	source.inputs.SessionProjects[coldPreClearThreadID] = source.inputs.SessionProjects["shared"]
	source.revision++
	source.mu.Unlock()
	// A retained cursor and a fresh read can both resolve to a journal that
	// the current project snapshot has yet to confirm.
	managerInvoke(t, owner, global, fetch)
	t.Run("cursor owner", func(t *testing.T) { requireProjectRefusal(t, owner, fetch) })
	entry, ok := owner.cfg.Past.Find(coldReplacementThreadID)
	if !ok {
		t.Fatal("missing replacement")
	}
	recordClearedInto(t, entry.StateDir, coldPreClearThreadID, coldReplacementThreadID)
	if _, err := owner.cfg.Past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	if got := managerInvoke(t, owner, global, read).Read.Thread.ID; got != coldReplacementThreadID {
		t.Fatalf("workspace read selected journal %s", got)
	}
	managerInvoke(t, owner, global, turns)
	t.Run("read owner", func(t *testing.T) { requireProjectRefusal(t, owner, read) })
	t.Run("turn owner", func(t *testing.T) { requireProjectRefusal(t, owner, turns) })
	source.mu.Lock()
	home.Current[2] = hubcore.TreeNode{ID: coldReplacementThreadID, Ref: ref, Kind: "session"}
	source.revision++
	source.mu.Unlock()
	t.Run("retired identity", func(t *testing.T) {
		if owner.managerTargets(t.Context(), project)(ref) {
			t.Fatal("replacement inherited the retired session's project")
		}
	})
	source.mu.Lock()
	delete(source.inputs.SessionProjects, coldPreClearThreadID)
	source.inputs.SessionProjects[coldReplacementThreadID] = source.inputs.SessionProjects["shared"]
	source.revision++
	source.mu.Unlock()
	allowed := owner.managerTargets(t.Context(), project)
	if !allowed(ref) || !allowed("local:"+coldReplacementThreadID) {
		t.Fatal("confirmed replacement was not available by both refs")
	}
	managerInvoke(t, owner, project, read)
	managerInvoke(t, owner, project, turns)
	managerInvoke(t, owner, project, fetch)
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

// startInProcessClient starts a client over transport, initializes it, and
// closes it when the test ends.
func startInProcessClient(ctx context.Context, t *testing.T, transport appwire.Transport) *appwire.Client {
	t.Helper()
	client := appwire.NewClient(transport)
	client.Start(ctx)
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.Initialize(ctx, appwire.InitializeParams{}); err != nil {
		t.Fatal(err)
	}
	return client
}

func newCompatAppWireClient(t *testing.T, operations *sessionOperations) *appwire.Client {
	t.Helper()
	transport, err := operations.server.NewInProcessTransport(t.Context())
	if err != nil {
		t.Fatalf("in-process AppWire transport: %v", err)
	}
	return startInProcessClient(t.Context(), t, transport)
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
func localDaemonCompatOperations(t *testing.T, register func(*appserver.Server)) (*sessionOperations, string) {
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
		}}
	}, http.DefaultClient)
	operations := newTestSessionOperations(t, hubcore.WebConfig{}, source)
	appserver.HandleTyped(operations.server.Router(), appwire.MethodThreadRead, operations.Read)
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
	operations, ref := localDaemonCompatOperations(t, func(daemon *appserver.Server) {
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
	peerClient := startInProcessClient(ctx, t, peerTransport)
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
	return coldClearedConfig(t, func(stateDir string) {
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
	})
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
			page, err := liveTranscriptWindowOwned(t.Context(), peerSource, appwire.ThreadTurnsListParams{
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
	cfg, sources := coldClearedConfig(t, func(stateDir string) {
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
	})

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
	peerClient := startInProcessClient(ctx, t, peerTransport)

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
	controllerClient := startInProcessClient(ctx, t, controllerTransport)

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
	awaitSubscriberCount(t, peerHub, membership, 0)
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
	peerClient := startInProcessClient(ctx, t, slow)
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

// A discarded saved diagnostic must not make an authoritative live read fail.
// A directory at the journal path makes an attempted read fail even as root.
// A live window that already supplies history is the whole answer. Saved
// metadata only enriches it, so an unreadable meta.json must not discard the
// live response and roll back its subscription; a read that needs saved turns
// still surfaces the failure, and a cancelled read still fails.
func TestMergePastThreadForReadKeepsTheLiveWindowWhenSavedMetaIsUnreadable(t *testing.T) {
	cfg, entry := seedPastSessionWithShellExits(t, 0, []shellRound{{exitCode: 0}})
	params := appwire.ThreadReadParams{Ref: "local:" + entry.Row().ID}
	if err := os.WriteFile(schema.SessionMetaPath(entry.StateDir, entry.Row().ID), []byte("{not json"), 0o600); err != nil {
		t.Fatalf("corrupt meta: %v", err)
	}
	live := appwire.Thread{
		ID:        entry.Row().ID,
		SessionID: entry.Row().ID,
		Turns:     []appwire.Turn{{ID: "turn_live", Status: appwire.TurnStatusCompleted}},
		Evener:    appwire.EvenerThread{Diagnostics: &appwire.EvenerDiagnostics{}, Tasks: &appwire.TaskAggregate{}},
	}

	got, err := mergePastThreadForRead(context.Background(), cfg, params, live, false)
	if err != nil {
		t.Fatalf("unreadable saved meta discarded the live window: %v", err)
	}
	if got.ID != live.ID || len(got.Turns) != 1 {
		t.Fatalf("live window changed: %+v", got)
	}

	if _, err := mergePastThreadForRead(context.Background(), cfg, params, appwire.Thread{ID: entry.Row().ID}, true); err == nil {
		t.Fatal("a read that depends on saved turns must surface an unreadable saved meta")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := mergePastThreadForRead(ctx, cfg, params, live, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled read = %v, want context.Canceled", err)
	}
}

func TestMergePastThreadForReadSkipsUnusedSavedDelegateDiagnostics(t *testing.T) {
	cfg, entry := seedPastSessionWithShellExits(t, 0, []shellRound{{exitCode: 0}})
	journalPath := filepath.Join(entry.StateDir, "sessions", entry.Row().ID, "delegates.jsonl")
	if err := os.MkdirAll(journalPath, 0o700); err != nil {
		t.Fatal(err)
	}
	store := task.NewTaskStore(entry.StateDir, entry.Row().ID)
	if _, err := store.Append([]task.TaskInput{{Type: task.TaskTypeVerify, Description: "saved-task", Prompt: "fixture"}}); err != nil {
		t.Fatal(err)
	}
	params := appwire.ThreadReadParams{Ref: "local:" + entry.Row().ID}
	for _, tc := range []struct {
		name             string
		includeTurns     bool
		emptyDiagnostics bool
		liveTasks        *appwire.TaskAggregate
	}{
		{name: "metadata with live tasks", liveTasks: &appwire.TaskAggregate{}},
		{name: "metadata with saved tasks"},
		{name: "empty live diagnostics", emptyDiagnostics: true},
		{name: "saved turn fallback", includeTurns: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			diagnostics := &appwire.EvenerDiagnostics{Tools: []appwire.EvenerToolInfo{{Name: "live-tool"}}}
			wantTools := 1
			if tc.emptyDiagnostics {
				diagnostics = &appwire.EvenerDiagnostics{}
				wantTools = 0
			}
			got, err := mergePastThreadForRead(context.Background(), cfg, params, appwire.Thread{
				ID: entry.Row().ID, SessionID: entry.Row().ID,
				Evener: appwire.EvenerThread{Diagnostics: diagnostics, Tasks: tc.liveTasks},
			}, tc.includeTurns)
			if err != nil {
				t.Fatalf("live read depended on unused saved delegate journal: %v", err)
			}
			if got.Evener.Diagnostics != diagnostics || len(got.Evener.Diagnostics.Tools) != wantTools {
				t.Fatalf("live diagnostics changed: %+v", got.Evener.Diagnostics)
			}
			if got.ModelProvider != entry.Row().Model || got.CWD != entry.Row().WorkingDir || got.CreatedAt != entry.Row().CreatedAt.Unix() {
				t.Fatalf("saved metadata fallback lost: %+v", got)
			}
			if tc.liveTasks != nil {
				if got.Evener.Tasks != tc.liveTasks || got.Evener.Tasks.Total != 0 {
					t.Fatalf("authoritative empty live tasks replaced: %+v", got.Evener.Tasks)
				}
			} else if got.Evener.Tasks == nil || got.Evener.Tasks.Total != 1 || got.Evener.Tasks.Remaining != 1 {
				t.Fatalf("saved task fallback lost: %+v", got.Evener.Tasks)
			}
			if tc.includeTurns && len(got.Turns) != 1 {
				t.Fatalf("saved turns = %d, want 1", len(got.Turns))
			}
			if !tc.includeTurns && len(got.Turns) != 0 {
				t.Fatalf("metadata read included turns: %+v", got.Turns)
			}
		})
	}
	t.Run("absent live diagnostics still consult saved journal", func(t *testing.T) {
		_, err := mergePastThreadForRead(context.Background(), cfg, params, appwire.Thread{ID: entry.Row().ID}, false)
		var pathErr *os.PathError
		if !errors.As(err, &pathErr) || pathErr.Path != journalPath {
			t.Fatalf("saved fallback error = %v, want PathError for %s", err, journalPath)
		}
	})
	t.Run("remote does not consult local fallback", func(t *testing.T) {
		live := appwire.Thread{ID: entry.Row().ID, Source: "remote", Evener: appwire.EvenerThread{Ref: "remote:" + entry.Row().ID}}
		got, err := mergePastThreadForRead(context.Background(), cfg, params, live, true)
		if err != nil || !reflect.DeepEqual(got, live) {
			t.Fatalf("remote read changed by local saved state: got=%+v err=%v", got, err)
		}
	})
}

// liveOwnerRelaySource answers a live read with the identity it serves under
// and no items: a daemon naming itself on a thread whose live projection has
// nothing to show yet, which is exactly the reply that makes the saved-history
// enrichment run.
type liveOwnerRelaySource struct {
	relayLifecycleSource
	threadID       string
	bootGeneration string
	epoch          uint64
}

func (s *liveOwnerRelaySource) ID() string { return appwire.LocalSourceID }

func (s *liveOwnerRelaySource) ReadThread(context.Context, appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	return appwire.ThreadReadResponse{
		Thread:         appwire.Thread{Evener: appwire.EvenerThread{Ref: "local:" + s.threadID}},
		BootGeneration: s.bootGeneration,
		Epoch:          s.epoch,
	}, nil
}

// TestLiveReplyOwnerRidesTheEnrichmentFailure pins the identity the client
// needs to retire the sequence it holds from a daemon that has been replaced.
//
// A live reply that carried a boot token and no items established an owner, so
// a failure of the saved-history enrichment that followed it must carry THAT
// owner, not "unknown-owner": the client uses the failure's identity to name
// the replacement, and an ownerless stamp leaves the outgoing daemon's hold
// sequence in place to outrank the replacement's first update.
func TestLiveReplyOwnerRidesTheEnrichmentFailure(t *testing.T) {
	cfg, entry, path := seedIndexedPastSession(t,
		execution("turn_m1", schema.NewTurn(schema.TurnUserInput, llm.User("question"))),
	)
	// The enrichment read fails on its own: the transcript cannot be decoded.
	// That is the failure whose stamp is under test, and its structured
	// diagnostic must survive.
	if err := os.WriteFile(path, []byte(`{"kind":"header","format_version":1}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sources := appsource.NewRegistry()
	sources.Add(&liveOwnerRelaySource{threadID: entry.Row().ID, bootGeneration: appwire.BootGeneration(7), epoch: 3})

	err := dispatchThreadReadOver(t, cfg, sources, appwire.ThreadReadParams{
		Ref: "local:" + entry.Row().ID, IncludeTurns: true, ItemLimit: 40, RequestGeneration: 1,
	})
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok {
		t.Fatalf("enrichment failure = %T %v, want a WireError", err, err)
	}
	data, ok := wire.Data.(appwire.HistoryReadErrorData)
	if !ok {
		t.Fatalf("enrichment failure data = %#v, want HistoryReadErrorData", wire.Data)
	}
	if data.BootGeneration != appwire.BootGeneration(7) {
		t.Fatalf("enrichment failure boot generation = %q, want the live reply's %q", data.BootGeneration, appwire.BootGeneration(7))
	}
	if data.Epoch == nil || *data.Epoch != 3 {
		t.Fatalf("enrichment failure epoch = %v, want the live reply's 3", data.Epoch)
	}
	// Only the identity changes; the diagnostic still says what went wrong with
	// the transcript.
	if data.EvenerErrorInfo != appwire.ErrorTranscriptHistoryFailed {
		t.Fatalf("enrichment failure info = %q, want %q", data.EvenerErrorInfo, appwire.ErrorTranscriptHistoryFailed)
	}
}

// TestOwnerlessLiveReplyKeepsUnknownOwner is the other direction over the same
// failing enrichment: a live reply that establishes no owner - here the hub's
// own transcript-only answer - must still stamp unknown-owner. Claiming an
// owner the read never established would clear a hold on a thread whose daemon
// may still be running.
func TestOwnerlessLiveReplyKeepsUnknownOwner(t *testing.T) {
	cfg, entry, path := seedIndexedPastSession(t,
		execution("turn_m1", schema.NewTurn(schema.TurnUserInput, llm.User("question"))),
	)
	if err := os.WriteFile(path, []byte(`{"kind":"header","format_version":1}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sources := appsource.NewRegistry()
	sources.Add(&liveOwnerRelaySource{threadID: entry.Row().ID, bootGeneration: appwire.DaemonlessBootGeneration})

	err := dispatchThreadReadOver(t, cfg, sources, appwire.ThreadReadParams{
		Ref: "local:" + entry.Row().ID, IncludeTurns: true, ItemLimit: 40, RequestGeneration: 1,
	})
	requireSavedHistoryFailureStamp(t, err, appwire.UnknownOwnerBootGeneration)
}

// liveManagerThread reports whether read proves the live original manager for
// instance: the daemon, not the saved transcript, served it with mutation
// authority and published conversation provenance.
func liveManagerThread(read appwire.ThreadReadResponse, instance string) bool {
	e := read.Thread.Evener
	return read.BootGeneration != "" && read.BootGeneration != appwire.DaemonlessBootGeneration &&
		e.InstanceID == instance && e.Manager && e.MutationStateAuthoritative &&
		e.ConversationProvenance != nil && e.ConversationProvenance.Authoritative
}

// liveRetryingThread is the live manager projection a retried read must
// return: the identity and provenance fields a saved transcript cannot carry.
func liveRetryingThread(sessionID string) appwire.Thread {
	return appwire.Thread{
		ID:        sessionID,
		SessionID: sessionID,
		Source:    "local",
		Evener: appwire.EvenerThread{
			Ref:                        "local:" + sessionID,
			InstanceID:                 sessionID,
			Manager:                    true,
			MutationStateAuthoritative: true,
			ConversationProvenance:     &appwire.ConversationProvenanceState{Version: 1, Authoritative: true, InstanceID: sessionID},
		},
	}
}

// recordingRetryWait records the pacing the retry asks for and returns at once.
type recordingRetryWait struct {
	mu     sync.Mutex
	delays []time.Duration
}

func (w *recordingRetryWait) wait(_ context.Context, delay time.Duration) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.delays = append(w.delays, delay)
	return nil
}

func (w *recordingRetryWait) recorded() []time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]time.Duration(nil), w.delays...)
}

// newLiveReadHub serves one scripted live source over a real hub RPC server,
// with the session's saved transcript available for the fallback path. read
// answers the source's live read for the session it learns only here.
func newLiveReadHub(t *testing.T, read func(sessionID string) (appsource.RelayReadResult, error), hooks hubcore.RelayLifecycleHooks) (*appwire.Client, *scriptedRelaySessionLease, string) {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-live-read-retry-0000000001")
	sessionID := buildRPCParentSession(t, stateDir)
	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	lease := &scriptedRelaySessionLease{
		deliveries: make(chan appsource.RelayDelivery),
		readFunc:   func(appwire.ThreadReadParams) (appsource.RelayReadResult, error) { return read(sessionID) },
	}
	source := &relaySessionTestSource{thread: liveRetryingThread(sessionID), lease: lease}
	sources := appsource.NewRegistry()
	sources.Add(source)
	appServer := newHubAppServer(testWebConfig(t, hubcore.WebConfig{
		Past:       past,
		RelayHooks: hooks,
	}), sources)
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	t.Cleanup(hub.Close)
	return dialHubRPCInitialized(t, hub), lease, sessionID
}

// newDaemonLiveReadHub serves a real LocalDaemonSource over an appserver
// daemon whose thread/read answers read(call). withRoster adds a live roster
// entry, so the caller's ownership recovery runs its re-resolve and its own
// live read before the saved transcript.
func newDaemonLiveReadHub(t *testing.T, read func(sessionID string, call int32) (appwire.ThreadReadResponse, error), withRoster bool, hooks hubcore.RelayLifecycleHooks) (*appwire.Client, *atomic.Int32, string) {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-daemon-live-read-0000000001")
	sessionID := buildRPCParentSession(t, stateDir)
	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	var calls atomic.Int32
	daemon := appserver.NewServer(appserver.ServerConfig{ServerName: "daemon", SourceID: "local"})
	appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(context.Context, appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		return read(sessionID, calls.Add(1))
	})
	upstream := httptest.NewServer(http.HandlerFunc(daemon.ServeWebSocket))
	t.Cleanup(upstream.Close)
	entry := rendezvous.Entry{
		SourceID: "local", ThreadID: sessionID, SessionID: sessionID,
		WorkspaceRef: "local:" + sessionID, Endpoint: upstream.URL, Protocol: appwire.ProtocolVersion,
	}
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{{Entry: entry}}
	}, http.DefaultClient)
	sources := appsource.NewRegistry()
	sources.Add(source)
	cfg := testWebConfig(t, hubcore.WebConfig{Past: past, RelayHooks: hooks})
	if withRoster {
		cfg.Roster = hubcore.NewRosterWithEntries(hubcore.LiveEntry{Entry: entry, SessionID: sessionID})
		previous := hubRosterRefresh
		hubRosterRefresh = func(context.Context, *hubcore.Roster) error { return nil }
		t.Cleanup(func() { hubRosterRefresh = previous })
	}
	appServer := newHubAppServer(cfg, sources)
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	t.Cleanup(hub.Close)
	return dialHubRPCInitialized(t, hub), &calls, sessionID
}

func liveReadParams(sessionID string) appwire.ThreadReadParams {
	return appwire.ThreadReadParams{Ref: "local:" + sessionID, IncludeTurns: true, ItemsView: "full"}
}

// TestHubRPCNonSubscribedReadRetriesTransientLiveFailure pins that a client
// read which loses one live read answers with the live manager, not with the
// persisted transcript. The saved projection carries no mutation authority and
// no published provenance, so the voice history baseline read saw a replaced
// manager identity and failed. The counting hook proves the retry, not the
// fixture, served the read.
func TestHubRPCNonSubscribedReadRetriesTransientLiveFailure(t *testing.T) {
	var attempts atomic.Int32
	waits := &recordingRetryWait{}
	var reads atomic.Int32
	client, lease, sessionID := newLiveReadHub(t, func(id string) (appsource.RelayReadResult, error) {
		if reads.Add(1) == 1 {
			return appsource.RelayReadResult{}, appwire.SessionUnavailable("relay connection ended before route publication")
		}
		return appsource.RelayReadResult{
			Response: appwire.ThreadReadResponse{Thread: liveRetryingThread(id), BootGeneration: "7"},
			Handoff:  &recordingRelayHandoff{committed: make(chan struct{}), aborted: make(chan struct{})},
		}, nil
	}, hubcore.RelayLifecycleHooks{
		BeforeReadThread: func() { attempts.Add(1) },
		RetryWait:        waits.wait,
	})
	response, err := client.ThreadRead(context.Background(), liveReadParams(sessionID))
	if err != nil {
		t.Fatalf("non-subscribed thread/read: %v", err)
	}
	if response.BootGeneration != "7" || !liveManagerThread(response, sessionID) {
		t.Fatalf("read answered with a saved projection instead of the live manager: boot=%q evener=%+v", response.BootGeneration, response.Thread.Evener)
	}
	if got := lease.readCallCount(); got != 2 {
		t.Fatalf("live read calls = %d, want the failed read and its retry", got)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("live read attempts through the relay = %d, want 2", got)
	}
	if got := waits.recorded(); len(got) != 0 {
		t.Fatalf("first retry waited %v, want it immediate", got)
	}
}

// TestHubRPCNonSubscribedReadRetriesSecondAttempt pins the paced attempt: the
// first retry is immediate, and only the second pays liveReadRetryDelay.
func TestHubRPCNonSubscribedReadRetriesSecondAttempt(t *testing.T) {
	waits := &recordingRetryWait{}
	var reads atomic.Int32
	client, lease, sessionID := newLiveReadHub(t, func(id string) (appsource.RelayReadResult, error) {
		if reads.Add(1) < 3 {
			return appsource.RelayReadResult{}, appwire.SessionUnavailable("relay connection ended during thread rejoin")
		}
		return appsource.RelayReadResult{
			Response: appwire.ThreadReadResponse{Thread: liveRetryingThread(id), BootGeneration: "7"},
			Handoff:  &recordingRelayHandoff{committed: make(chan struct{}), aborted: make(chan struct{})},
		}, nil
	}, hubcore.RelayLifecycleHooks{RetryWait: waits.wait})
	response, err := client.ThreadRead(context.Background(), liveReadParams(sessionID))
	if err != nil {
		t.Fatalf("non-subscribed thread/read: %v", err)
	}
	if !liveManagerThread(response, sessionID) {
		t.Fatalf("third attempt did not serve the live manager: %+v", response.Thread.Evener)
	}
	if got := lease.readCallCount(); got != liveReadAttempts {
		t.Fatalf("live read calls = %d, want %d", got, liveReadAttempts)
	}
	if got := waits.recorded(); len(got) != 1 || got[0] != liveReadRetryDelay {
		t.Fatalf("retry waits = %v, want one %s", got, liveReadRetryDelay)
	}
}

// TestHubRPCNonSubscribedReadRetryExhaustionReturnsPastTranscript pins the
// production budget and sequence: three retried live reads, then the caller's
// ownership recovery performs its own live read, and only then does the saved
// transcript answer.
func TestHubRPCNonSubscribedReadRetryExhaustionReturnsPastTranscript(t *testing.T) {
	var attempts atomic.Int32
	client, calls, sessionID := newDaemonLiveReadHub(t, func(string, int32) (appwire.ThreadReadResponse, error) {
		return appwire.ThreadReadResponse{}, appwire.SessionUnavailable("canonical actor read failed")
	}, true, hubcore.RelayLifecycleHooks{BeforeReadThread: func() { attempts.Add(1) }})
	response, err := client.ThreadRead(context.Background(), liveReadParams(sessionID))
	if err != nil {
		t.Fatalf("non-subscribed thread/read: %v", err)
	}
	if response.Thread.ID != sessionID || response.BootGeneration != appwire.DaemonlessBootGeneration || response.Thread.Evener.MutationStateAuthoritative {
		t.Fatalf("exhausted live read = %+v (boot %q), want the saved transcript", response.Thread.Evener, response.BootGeneration)
	}
	if got := calls.Load(); got != liveReadAttempts+1 {
		t.Fatalf("daemon thread/read calls = %d, want %d retried reads plus the caller's recovery read", got, liveReadAttempts+1)
	}
	if got := attempts.Load(); got != liveReadAttempts+1 {
		t.Fatalf("live read attempts through the relay = %d, want %d", got, liveReadAttempts+1)
	}
}

// TestHubRPCNonSubscribedReadRetriesRealRelayFailure runs the retry over a real
// LocalDaemonSource and RelaySession: the fake daemon fails one read and serves
// the next, and the client read still returns the live manager.
func TestHubRPCNonSubscribedReadRetriesRealRelayFailure(t *testing.T) {
	var attempts atomic.Int32
	client, calls, sessionID := newDaemonLiveReadHub(t, func(id string, call int32) (appwire.ThreadReadResponse, error) {
		if call == 1 {
			return appwire.ThreadReadResponse{}, appwire.SessionUnavailable("relay connection ended before route publication")
		}
		return appwire.ThreadReadResponse{Thread: liveRetryingThread(id), BootGeneration: "7"}, nil
	}, false, hubcore.RelayLifecycleHooks{BeforeReadThread: func() { attempts.Add(1) }})
	response, err := client.ThreadRead(context.Background(), liveReadParams(sessionID))
	if err != nil {
		t.Fatalf("non-subscribed thread/read: %v", err)
	}
	if !liveManagerThread(response, sessionID) {
		t.Fatalf("real relay retry did not serve the live manager: boot=%q evener=%+v", response.BootGeneration, response.Thread.Evener)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("daemon thread/read calls = %d, want a failed read and its retry", got)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("live read attempts through the relay = %d, want 2", got)
	}
}

// TestHubRPCNonSubscribedReadStopsRetryingSlowFailure pins the retry budget: a
// persistent slow failure is read once, because the caller's recovery read must
// still fit inside the client's thread/read deadline before the saved answer.
func TestHubRPCNonSubscribedReadStopsRetryingSlowFailure(t *testing.T) {
	client, lease, sessionID := newLiveReadHub(t, func(string) (appsource.RelayReadResult, error) {
		time.Sleep(liveReadRetryBudget + 50*time.Millisecond)
		return appsource.RelayReadResult{}, appwire.SessionUnavailable("relay session is unavailable")
	}, hubcore.RelayLifecycleHooks{})
	response, err := client.ThreadRead(context.Background(), liveReadParams(sessionID))
	if err != nil {
		t.Fatalf("non-subscribed thread/read: %v", err)
	}
	if response.Thread.Evener.MutationStateAuthoritative {
		t.Fatalf("slow failure did not fall back to the saved transcript: %+v", response.Thread.Evener)
	}
	if got := lease.readCallCount(); got != 1 {
		t.Fatalf("live read calls = %d, want the slow failure read only", got)
	}
}

// TestHubRPCNonSubscribedReadDoesNotRetryTerminalFailure pins the transient
// filter: a terminal refusal is read once and still answers from the saved
// transcript under the documented non-subscribing contract.
func TestHubRPCNonSubscribedReadDoesNotRetryTerminalFailure(t *testing.T) {
	client, lease, sessionID := newLiveReadHub(t, func(string) (appsource.RelayReadResult, error) {
		return appsource.RelayReadResult{}, appwire.InvalidParams("read refused")
	}, hubcore.RelayLifecycleHooks{})
	response, err := client.ThreadRead(context.Background(), liveReadParams(sessionID))
	if err != nil {
		t.Fatalf("non-subscribed thread/read: %v", err)
	}
	if response.Thread.Evener.MutationStateAuthoritative {
		t.Fatalf("terminal failure did not fall back to the saved transcript: %+v", response.Thread.Evener)
	}
	if got := lease.readCallCount(); got != 1 {
		t.Fatalf("live read calls = %d, want the terminal read only", got)
	}
}

// TestHubRPCNonSubscribedReadDoesNotRetryDeadSession pins the dead-session
// short circuit: the caller's recovery refreshes the roster and answers from
// the saved transcript without spending the retry budget on a gone session.
func TestHubRPCNonSubscribedReadDoesNotRetryDeadSession(t *testing.T) {
	client, lease, sessionID := newLiveReadHub(t, func(id string) (appsource.RelayReadResult, error) {
		return appsource.RelayReadResult{}, appwire.SessionUnavailable("thread not found: " + id)
	}, hubcore.RelayLifecycleHooks{})
	response, err := client.ThreadRead(context.Background(), liveReadParams(sessionID))
	if err != nil {
		t.Fatalf("non-subscribed thread/read: %v", err)
	}
	if response.Thread.Evener.MutationStateAuthoritative {
		t.Fatalf("dead session did not fall back to the saved transcript: %+v", response.Thread.Evener)
	}
	if got := lease.readCallCount(); got != 1 {
		t.Fatalf("live read calls = %d, want the dead-session read only", got)
	}
}

// sourceRetryHub is one live local daemon behind a registry whose local source
// a test may transiently unregister, plus the seams that observe the read's
// resolution retry and its daemon calls.
type sourceRetryHub struct {
	client    *appwire.Client
	session   string
	sources   *appsource.Registry
	refreshes *atomic.Int32
	calls     *atomic.Int32
}

// newSourceRetryHub builds the hub a resolution retry needs: a scripted live
// daemon for one saved session, a matched roster entry, and a roster-refresh
// seam the test counts. republish makes the seam put the transiently
// unregistered source back: the roster refresh does not register sources
// itself, so it is the concurrent registration that repairs the registry while
// the refresh's window is open. The daemon answers every thread/read with the
// live manager projection, so a live answer and a saved answer differ only in
// authority.
func newSourceRetryHub(t *testing.T, republish bool, configure ...func(*hubcore.WebConfig)) *sourceRetryHub {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-source-retry-0000000001")
	sessionID := buildRPCParentSession(t, stateDir)
	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	var calls atomic.Int32
	daemon := appserver.NewServer(appserver.ServerConfig{ServerName: "daemon", SourceID: "local"})
	appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(context.Context, appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		calls.Add(1)
		return appwire.ThreadReadResponse{Thread: liveRetryingThread(sessionID), BootGeneration: "7"}, nil
	})
	upstream := httptest.NewServer(http.HandlerFunc(daemon.ServeWebSocket))
	t.Cleanup(upstream.Close)
	entry := rendezvous.Entry{
		SourceID: "local", ThreadID: sessionID, SessionID: sessionID,
		WorkspaceRef: "local:" + sessionID, Endpoint: upstream.URL, Protocol: appwire.ProtocolVersion,
	}
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{{Entry: entry}}
	}, http.DefaultClient)
	sources := appsource.NewRegistry()
	sources.Add(source)
	cfg := testWebConfig(t, hubcore.WebConfig{
		Past:   past,
		Roster: hubcore.NewRosterWithEntries(hubcore.LiveEntry{Entry: entry, SessionID: sessionID}),
	})
	for _, apply := range configure {
		apply(&cfg)
	}
	var refreshes atomic.Int32
	previous := hubRosterRefresh
	hubRosterRefresh = func(context.Context, *hubcore.Roster) error {
		refreshes.Add(1)
		if republish {
			sources.Add(source)
		}
		return nil
	}
	t.Cleanup(func() { hubRosterRefresh = previous })
	appServer := newHubAppServer(cfg, sources)
	t.Cleanup(func() { _ = appServer.Shutdown(context.Background()) })
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	t.Cleanup(hub.Close)
	return &sourceRetryHub{
		client:    dialHubRPCInitialized(t, hub),
		session:   sessionID,
		sources:   sources,
		refreshes: &refreshes,
		calls:     &calls,
	}
}

// TestHubRPCThreadReadRetriesTransientSourceResolution pins the follow-up to
// #5742: a read whose source cannot be resolved yet must refresh the roster and
// resolve again before it answers from the persisted transcript. The saved
// projection carries no mutation authority and no provenance, so clients read
// it as a replaced manager. Here the local source is transiently unregistered
// and a registration lands while the refresh's window is open, so the retried
// resolution serves the live manager.
func TestHubRPCThreadReadRetriesTransientSourceResolution(t *testing.T) {
	fixture := newSourceRetryHub(t, true)
	// The registration lost its race with the read: the source is gone when the
	// read resolves it, and it is registered again during the refresh.
	fixture.sources.Remove("local")

	response, err := fixture.client.ThreadRead(context.Background(), liveReadParams(fixture.session))
	if err != nil {
		t.Fatalf("thread/read: %v", err)
	}
	if response.BootGeneration != "7" || !liveManagerThread(response, fixture.session) {
		t.Fatalf("transient resolution failure answered with the saved projection: boot=%q evener=%+v", response.BootGeneration, response.Thread.Evener)
	}
	if got := fixture.refreshes.Load(); got != 1 {
		t.Fatalf("roster refreshes = %d, want the one retry's refresh", got)
	}
	if got := fixture.calls.Load(); got != 1 {
		t.Fatalf("daemon thread/read calls = %d, want the live read only", got)
	}
}

// TestHubRPCThreadReadKeepsTargetDeletedResolutionTerminal pins the fence: a
// target-deleted refusal on source resolution stays terminal and spends no
// roster refresh. The deletion publishes between the read's entry check and the
// resolution's own check under the ownership alias, exactly the window a retry
// must not widen.
func TestHubRPCThreadReadKeepsTargetDeletedResolutionTerminal(t *testing.T) {
	store, err := hubcore.NewDeletionStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	original := deletionTargetState
	var checks atomic.Int32
	deletionTargetState = func(*hubcore.DeletionStore, string, string) (hubcore.DeletionState, bool) {
		// The subscription admission and the read's own entry check pass; the
		// deletion publishes before the resolution fences the target under the
		// ownership alias.
		return hubcore.DeletionStateDeleting, checks.Add(1) > 2
	}
	t.Cleanup(func() { deletionTargetState = original })
	fixture := newSourceRetryHub(t, false, func(cfg *hubcore.WebConfig) { cfg.DeletionStore = store })

	_, err = fixture.client.ThreadRead(context.Background(), liveReadParams(fixture.session))
	if !isTargetDeletedError(err) {
		t.Fatalf("deleting resolution error = %T %v, want targetDeleted", err, err)
	}
	// The first check is the subscription admission resolver, the second is the
	// read's own entry fence, and the third is the one
	// sourceForThreadWithDeletionFence runs. Pinning the count keeps this test
	// exercising the resolution branch instead of an earlier check.
	if got := checks.Load(); got != 3 {
		t.Fatalf("deletion checks = %d, want admission, entry, and the resolution fence", got)
	}
	if got := fixture.refreshes.Load(); got != 0 {
		t.Fatalf("roster refreshes = %d, want none for a target-deleted fence", got)
	}
	if got := fixture.calls.Load(); got != 0 {
		t.Fatalf("daemon thread/read calls = %d, want no live read", got)
	}
}

// TestHubRPCThreadReadResolutionRetryExhaustionServesSavedHistory pins the
// fallback #5749 keeps: when the refreshed resolution still fails, the read
// answers from the persisted transcript exactly as before, after one refresh
// and without spending a live read.
func TestHubRPCThreadReadResolutionRetryExhaustionServesSavedHistory(t *testing.T) {
	fixture := newSourceRetryHub(t, false)
	fixture.sources.Remove("local")

	response, err := fixture.client.ThreadRead(context.Background(), liveReadParams(fixture.session))
	if err != nil {
		t.Fatalf("thread/read: %v", err)
	}
	if response.Thread.ID != fixture.session || response.BootGeneration != appwire.DaemonlessBootGeneration || response.Thread.Evener.MutationStateAuthoritative {
		t.Fatalf("exhausted resolution = %+v (boot %q), want the saved transcript", response.Thread.Evener, response.BootGeneration)
	}
	if got := fixture.refreshes.Load(); got != 1 {
		t.Fatalf("roster refreshes = %d, want the single retry's refresh", got)
	}
	if got := fixture.calls.Load(); got != 0 {
		t.Fatalf("daemon thread/read calls = %d, want no live read", got)
	}
}

// TestResolveReadSourceKeepsTheFirstErrorWhenTheRetryFails pins the error the
// saved-history fallback reports when there is no past entry: the retry's own
// failure does not replace the first resolution error, and the retry happens
// exactly once.
func TestResolveReadSourceKeepsTheFirstErrorWhenTheRetryFails(t *testing.T) {
	sources := appsource.NewRegistry()
	cfg := hubcore.WebConfig{Roster: hubcore.NewRosterWithEntries()}
	var refreshes atomic.Int32
	previous := hubRosterRefresh
	hubRosterRefresh = func(context.Context, *hubcore.Roster) error {
		refreshes.Add(1)
		return nil
	}
	t.Cleanup(func() { hubRosterRefresh = previous })

	_, err := resolveReadSource(t.Context(), cfg, sources, appwire.ThreadReadParams{Ref: localAppRef(webTestSessionID)})
	if !errors.Is(err, appsource.ErrSourceNotFound) {
		t.Fatalf("resolution error = %v, want the first attempt's source-not-found error", err)
	}
	if got := refreshes.Load(); got != 1 {
		t.Fatalf("roster refreshes = %d, want exactly one", got)
	}
}

// TestThreadReadKeepsPendingAskPageTerminalWithoutARetry pins that a
// pending-ask page is neither retried nor answered from saved history: the page
// names a live ask set that only a resolved source can answer.
func TestThreadReadKeepsPendingAskPageTerminalWithoutARetry(t *testing.T) {
	cfg := hubcore.WebConfig{Roster: hubcore.NewRosterWithEntries()}
	var refreshes atomic.Int32
	previous := hubRosterRefresh
	hubRosterRefresh = func(context.Context, *hubcore.Roster) error {
		refreshes.Add(1)
		return nil
	}
	t.Cleanup(func() { hubRosterRefresh = previous })
	// No local source: the page's resolution fails before any page can be read.
	operations := newProjectReadOperations(t, cfg, nil)
	revision, offset, limit := uint64(0), 0, 1

	response, err := operations.read(context.Background(), appwire.ThreadReadParams{
		Ref:                       localAppRef(webTestSessionID),
		ExpectedAskRevision:       &revision,
		ExpectedAskBootGeneration: "boot-1",
		Offset:                    &offset,
		Limit:                     &limit,
	}, false)
	if !errors.Is(err, appsource.ErrSourceNotFound) {
		t.Fatalf("pending ask page error = %v, want the source-missing refusal", err)
	}
	if response.Thread.ID != "" || response.PendingAskPage != nil {
		t.Fatalf("pending ask page answered without a source: %+v", response)
	}
	if got := refreshes.Load(); got != 0 {
		t.Fatalf("roster refreshes = %d, want none for a pending ask page", got)
	}
}

// unfinishedInputFixture is what a daemon killed after it accepted a message
// and a queued follow-up, and before it recorded either, leaves on disk.
type unfinishedInputFixture struct {
	t        *testing.T
	root     string
	stateDir string
	runDir   string
	meta     schema.SessionMeta
	// prober answers for the daemons whose files stand in runDir.
	prober hubcore.Prober
}

const (
	unfinishedStartID = "unfinished-start"
	unfinishedQueueID = "unfinished-queue"
)

func newUnfinishedInputFixture(t *testing.T) *unfinishedInputFixture {
	t.Helper()
	const project = "project-unfinished-0000000000"
	running := t.TempDir()
	sess, err := agent.NewSession(
		llm.NewClient(),
		provider.NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		agent.SessionConfig{StateDir: filepath.Join(running, "projects", project), Sandbox: "off"},
	)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	ref := localAppRef(sess.ID())
	if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		Ref: ref, ClientMutationID: unfinishedStartID, Input: []appwire.InputItem{{Type: "text", Text: "accepted message"}},
	}); err != nil {
		t.Fatalf("accept start: %v", err)
	}
	if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
		Ref: ref, ClientMutationID: unfinishedQueueID, Input: []appwire.InputItem{{Type: "text", Text: "queued message"}},
	}); err != nil {
		t.Fatalf("accept queue: %v", err)
	}
	// The files as they are now are the ones a kill leaves: closing the
	// session would settle it first.
	crashed := t.TempDir()
	if err := os.CopyFS(crashed, os.DirFS(running)); err != nil {
		t.Fatal(err)
	}
	return &unfinishedInputFixture{
		t: t, root: crashed, stateDir: filepath.Join(crashed, "projects", project), runDir: t.TempDir(), meta: sess.Meta(),
		prober: fakeProber{shouldFail: true},
	}
}

func (f *unfinishedInputFixture) journalPath() string {
	return filepath.Join(f.stateDir, "mutations", f.meta.ID+".json")
}

// read is a fresh client's subscribing read of the saved session.
func (f *unfinishedInputFixture) read() appwire.Thread {
	f.t.Helper()
	indexPastTranscriptForTest(f.t, f.stateDir, f.meta.ID)
	roster := hubcore.NewRoster(f.runDir, f.prober)
	roster.Refresh()
	cfg := hubcore.WebConfig{
		Past:   newRebuiltPastIndex(f.t, filepath.Join(f.root, "projects", "*")),
		Roster: roster,
		RunDir: f.runDir,
	}
	response := dispatchColdThreadRead(f.t, cfg, newExitedLocalRegistry(), appwire.ThreadReadParams{
		Ref: localAppRef(f.meta.ID), IncludeTurns: true, ItemLimit: 40,
	})
	return response.Thread
}

func pendingMutationIDs(thread appwire.Thread) []string {
	var ids []string
	for _, pending := range thread.Evener.PendingMutations {
		ids = append(ids, pending.ClientMutationID)
	}
	return ids
}

func recordedMutationIDs(thread appwire.Thread) []string {
	var ids []string
	for _, item := range flattenTestItems(thread.Turns) {
		if item.ClientMutationID != "" {
			ids = append(ids, item.ClientMutationID)
		}
	}
	return ids
}

// The journal is the only place a killed daemon's accepted input still exists,
// so a cold read has to report it, or the person types the message again and it
// runs twice. Once a resumed daemon has recorded it, the transcript is its one
// representation.
func TestColdReadReportsAcceptedInputUntilTheResumedSessionRecordsIt(t *testing.T) {
	f := newUnfinishedInputFixture(t)
	journal, err := os.ReadFile(f.journalPath())
	if err != nil {
		t.Fatal(err)
	}

	waiting := f.read()
	if got, want := pendingMutationIDs(waiting), []string{unfinishedQueueID, unfinishedStartID}; !slices.Equal(got, want) {
		t.Fatalf("cold read pending mutations = %q, want %q", got, want)
	}
	if got, want := waiting.Evener.Queue.ClientMutationIDs, []string{unfinishedQueueID}; !slices.Equal(got, want) {
		t.Errorf("cold read queue = %q, want %q", got, want)
	}
	if waiting.Evener.WaitingInputUnknown {
		t.Error("cold read says its waiting input is unknown although it names it")
	}
	if got := recordedMutationIDs(waiting); len(got) != 0 {
		t.Errorf("cold read records %q before anything ran", got)
	}
	if after, err := os.ReadFile(f.journalPath()); err != nil || !bytes.Equal(after, journal) {
		t.Errorf("cold read changed the journal (err %v)", err)
	}

	client := llm.NewClient()
	client.Register(&idempotencyTurnAdapter{})
	client.Register(&retirementNamerAdapter{})
	resumed, err := agent.RestoreSessionFromMetaWithConfig(
		client,
		provider.WithCheapModel(provider.NewOpenAIProfile("gpt-5.2"), retirementNamerProvider+"/namer"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		f.meta,
		agent.RestoreSessionConfig{StateDir: f.stateDir},
	)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	defer resumed.Close()
	if _, ran, err := resumed.ProcessClientMutationStart(t.Context(), nil); err != nil || !ran {
		t.Fatalf("resumed start: ran=%v err=%v", ran, err)
	}
	for ran := true; ran; {
		if _, ran, err = resumed.ProcessPendingUserInput(t.Context(), nil); err != nil {
			t.Fatalf("resumed queue: %v", err)
		}
	}
	resumed.Close()

	settled := f.read()
	if got := pendingMutationIDs(settled); len(got) != 0 || settled.Evener.Queue.Depth != 0 {
		t.Errorf("after the resumed run: pending %q and queue depth %d, want neither", got, settled.Evener.Queue.Depth)
	}
	if got, want := recordedMutationIDs(settled), []string{unfinishedStartID, unfinishedQueueID}; !slices.Equal(got, want) {
		t.Errorf("after the resumed run the transcript records %q, want each message once: %q", got, want)
	}
}

// A running daemon answers for its own input. A saved read made while it
// cannot be reached must not answer from the file it is changing.
func TestSavedReadLeavesARunningDaemonsInputToIt(t *testing.T) {
	f := newUnfinishedInputFixture(t)
	writeRendezvous(t, f.runDir, localEntry("http://127.0.0.1:1", f.meta.ID))
	f.prober = fakeProber{sessionID: f.meta.ID, status: appwire.ThreadStatusActive}
	thread := f.read()
	if got := pendingMutationIDs(thread); len(got) != 0 || thread.Evener.Queue.Depth != 0 {
		t.Fatalf("saved read of a running session reports pending %q and queue depth %d, want neither", got, thread.Evener.Queue.Depth)
	}
	if !thread.Evener.WaitingInputUnknown {
		t.Error("saved read of a running session passes for an answer about its waiting input")
	}
}

// The journal is one part of a saved session. Damage to it costs the waiting
// input and nothing else.
func TestColdReadServesTheSessionWhenItsJournalCannotBeRead(t *testing.T) {
	for _, tc := range []struct {
		name    string
		damage  func(path string) error
		unknown bool
	}{
		// A session without a journal never accepted input, so it owes none.
		{"missing", os.Remove, false},
		{"torn", func(path string) error { return os.Truncate(path, 40) }, true},
		{"another version", func(path string) error {
			return os.WriteFile(path, []byte(`{"version":99,"session_id":"other","inputs":[]}`), 0o600)
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUnfinishedInputFixture(t)
			if err := tc.damage(f.journalPath()); err != nil {
				t.Fatal(err)
			}
			thread := f.read()
			if thread.ID != f.meta.ID || thread.Status.Type != appwire.ThreadStatusNotLoaded {
				t.Errorf("cold read = %q in status %q, want session %q saved", thread.ID, thread.Status.Type, f.meta.ID)
			}
			if got := pendingMutationIDs(thread); len(got) != 0 {
				t.Errorf("cold read pending mutations = %q from an unreadable journal", got)
			}
			if got := thread.Evener.WaitingInputUnknown; got != tc.unknown {
				t.Errorf("cold read says its waiting input is unknown = %v, want %v", got, tc.unknown)
			}
		})
	}
}
