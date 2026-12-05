package apphistory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appitempaging"
)

func conversationParams() appwire.ThreadContentParams {
	no := false
	return appwire.ThreadContentParams{IncludeThinking: &no, IncludeToolCalls: &no, IncludeToolCallIntents: &no, IncludeSystemMessages: &no, IncludeDiagnostics: &no}
}

// A source page uses the same positioned-candidate selection and opaque cursor
// as a transcript producer. The adapter is exercised across real page boundaries.
type historyFixture struct {
	candidates   []appitempaging.TranscriptItemCandidate
	reads, lists int
	held         *appwire.SnapshotIdentity
}

func fixtureHistory() *historyFixture {
	f := &historyFixture{}
	for i := 1; i <= 205; i++ {
		kind := "commandExecution"
		if i%20 == 1 {
			kind = "agentMessage"
		}
		position := appwire.ThreadItemPosition{Entry: uint64(i), Item: 0}
		f.candidates = append(f.candidates, appitempaging.TranscriptItemCandidate{TurnID: "turn", Turn: appwire.Turn{ID: "turn"}, Position: position, Item: appwire.ThreadItem{Type: kind, ID: strconv.Itoa(i), TranscriptKey: strconv.Itoa(i), Position: &position, TurnID: "turn", Text: strconv.Itoa(i), Output: "tool-data"}})
	}
	return f
}

func (f *historyFixture) page(before *appwire.ThreadItemPosition, limit int) (appwire.ThreadTurnsListResponse, error) {
	selected, older, err := appitempaging.SelectCandidates(f.candidates, before, limit)
	if err != nil {
		return appwire.ThreadTurnsListResponse{}, err
	}
	turns, err := appitempaging.RegroupTurnFragments(appitempaging.NormalizeProjectedItemCompleteness(selected))
	if err != nil {
		return appwire.ThreadTurnsListResponse{}, err
	}
	cursor := ""
	if older {
		cursor, err = appitempaging.EncodeCursor(appitempaging.CursorIdentity{ThreadRef: "local:thread", Incarnation: "inc", ProjectionVersion: 1}, selected[0].Position)
	}
	return appwire.ThreadTurnsListResponse{Data: turns, NextCursor: cursor, Snapshot: &appwire.SnapshotIdentity{Incarnation: "inc", Length: 205}, BootGeneration: "7", Epoch: 3, Authoritative: true}, err
}
func (f *historyFixture) read(_ context.Context, p appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	f.reads++
	f.held = p.HeldSnapshot
	if p.Selection() != 0 {
		return appwire.ThreadReadResponse{}, errors.New("shared source was filtered")
	}
	page, err := f.page(nil, p.ItemLimit)
	response := appwire.ThreadReadResponse{Thread: appwire.Thread{ID: "thread", Turns: page.Data}, OlderCursor: page.NextCursor, Snapshot: page.Snapshot, BootGeneration: page.BootGeneration, Epoch: page.Epoch, Authoritative: true, RequestGeneration: p.RequestGeneration}
	response.Thread.Evener.Diagnostics = &appwire.EvenerDiagnostics{}
	response.Thread.Evener.MutationStateAuthoritative = true
	if !p.IncludeTurns {
		response.Thread.Turns = nil
		response.OlderCursor = ""
	}
	return response, err
}
func (f *historyFixture) list(_ context.Context, p appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
	f.lists++
	if p.Selection() != 0 {
		return appwire.ThreadTurnsListResponse{}, errors.New("shared source was filtered")
	}
	var before appwire.ThreadItemPosition
	if p.Before != nil {
		before = *p.Before
	} else {
		var err error
		before, err = appitempaging.DecodeCursor(p.Cursor, appitempaging.CursorIdentity{ThreadRef: "local:thread", Incarnation: "inc", ProjectionVersion: 1})
		if err != nil {
			return appwire.ThreadTurnsListResponse{}, err
		}
	}
	return f.page(&before, p.ItemLimit)
}
func ids(turns []appwire.Turn) []string {
	var out []string
	for _, turn := range turns {
		for _, item := range turn.Items {
			out = append(out, item.ID)
		}
	}
	return out
}

func TestSelectedHistoryFillsPagesAndReachesOldest(t *testing.T) {
	t.Parallel()
	f := fixtureHistory()
	content := conversationParams()
	r, err := Read(t.Context(), appwire.ThreadReadParams{ThreadContentParams: content, Ref: "local:thread", IncludeTurns: true, ItemLimit: 3, RequestGeneration: 12}, f.read, f.list)
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(r.Thread.Turns); !reflect.DeepEqual(got, []string{"161", "181", "201"}) {
		t.Fatalf("first page=%v", got)
	}
	if r.Thread.Evener.Diagnostics != nil || !r.Thread.Evener.MutationStateAuthoritative || r.RequestGeneration != 12 || r.BootGeneration != "7" || r.Epoch != 3 || !r.Authoritative {
		t.Fatal("envelope filtering lost authority or retained diagnostics")
	}
	if r.Snapshot.Incarnation == "inc" || sourceSnapshot(r.Snapshot, content.Selection()).Incarnation != "inc" {
		t.Fatal("snapshot not bound to selection")
	}
	all := ids(r.Thread.Turns)
	for cursor := r.OlderCursor; cursor != ""; {
		page, err := List(t.Context(), appwire.ThreadTurnsListParams{ThreadContentParams: content, Ref: "local:thread", Cursor: cursor, ItemLimit: 3}, f.list)
		if err != nil {
			t.Fatal(err)
		}
		if len(ids(page.Data)) == 0 {
			t.Fatal("empty intermediate page")
		}
		all = append(ids(page.Data), all...)
		cursor = page.NextCursor
	}
	var want []string
	for i := 1; i <= 201; i += 20 {
		want = append(want, strconv.Itoa(i))
	}
	if !reflect.DeepEqual(all, want) {
		t.Fatalf("paged ids=%v want=%v", all, want)
	}
}

func TestSelectedHistoryViewChangesFenceCursorAndHeldSnapshot(t *testing.T) {
	t.Parallel()
	f := fixtureHistory()
	p := appwire.ThreadReadParams{ThreadContentParams: conversationParams(), Ref: "local:thread", IncludeTurns: true, ItemLimit: 2}
	r, err := Read(t.Context(), p, f.read, f.list)
	if err != nil {
		t.Fatal(err)
	}
	changed := p.ThreadContentParams
	changed.IncludeThinking = nil
	_, err = List(t.Context(), appwire.ThreadTurnsListParams{ThreadContentParams: changed, Ref: p.Ref, Cursor: r.OlderCursor}, f.list)
	var wire appwire.WireError
	if !errors.As(err, &wire) || wire.Code != appwire.TranscriptItemCursorStale().Code {
		t.Fatalf("different view cursor accepted: %v", err)
	}
	p.HeldSnapshot = r.Snapshot
	p.ThreadContentParams = changed
	_, err = Read(t.Context(), p, f.read, f.list)
	if err != nil {
		t.Fatal(err)
	}
	if f.held != nil {
		t.Fatal("incompatible held snapshot sent to source")
	}
	p.ThreadContentParams = conversationParams()
	_, err = Read(t.Context(), p, f.read, f.list)
	if err != nil {
		t.Fatal(err)
	}
	if f.held == nil || f.held.Incarnation != "inc" {
		t.Fatal("compatible held snapshot not restored to source identity")
	}
}

func TestWindowedHistoryViewFencesHeldSnapshot(t *testing.T) {
	t.Parallel()
	f := fixtureHistory()
	p := appwire.ThreadReadParams{
		Ref: "local:thread", IncludeTurns: true, ItemLimit: 2,
		TurnWindow: &appwire.ThreadTurnWindow{Latest: 1},
		ItemTypes:  []string{"messages"},
	}
	r, err := Read(t.Context(), p, f.read, f.list)
	if err != nil {
		t.Fatal(err)
	}
	if r.Snapshot == nil || r.Snapshot.Incarnation == "inc" {
		t.Fatalf("windowed snapshot = %+v, want view-fenced incarnation", r.Snapshot)
	}
	p.HeldSnapshot = r.Snapshot
	if _, err := Read(t.Context(), p, f.read, f.list); err != nil {
		t.Fatal(err)
	}
	if f.held == nil || f.held.Incarnation != "inc" {
		t.Fatalf("compatible held snapshot sent as %+v, want source incarnation", f.held)
	}
	p.ItemTypes = []string{"reasoning"}
	if _, err := Read(t.Context(), p, f.read, f.list); err != nil {
		t.Fatal(err)
	}
	if f.held != nil {
		t.Fatal("incompatible window held snapshot sent to source")
	}
}

// A window has one content filter: the exact item types its view identity
// names. A coarse messages selection is translated into that predicate at this
// boundary, so the per-turn limit the window names survives and the legacy
// global selection never re-pages a window.
func TestWindowedHistoryTranslatesCoarseMessagesIntoItemTypes(t *testing.T) {
	t.Parallel()
	f := fixtureHistory()
	p := appwire.ThreadReadParams{
		ThreadContentParams: conversationParams(), Ref: "local:thread", IncludeTurns: true, ItemLimit: 2,
		TurnWindow: &appwire.ThreadTurnWindow{Latest: 1},
	}
	var seen appwire.ThreadReadParams
	r, err := Read(t.Context(), p, func(ctx context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		seen = params
		return f.read(ctx, params)
	}, f.list)
	if err != nil {
		t.Fatal(err)
	}
	if seen.Selection() != 0 || !slices.Contains(seen.ItemTypes, "messages") || seen.ItemLimit != 2 {
		t.Fatalf("windowed source request = selection %v types %v limit %d, want messages types at the window's per-turn limit", seen.Selection(), seen.ItemTypes, seen.ItemLimit)
	}
	if f.lists != 0 {
		t.Fatalf("windowed read fell back to legacy global paging (%d list calls)", f.lists)
	}
	if got := ids(r.Thread.Turns); !reflect.DeepEqual(got, []string{"204", "205"}) {
		t.Fatalf("windowed page=%v, want the source's own window page", got)
	}
}

// A window continuation cursor names the exact-type view it resumes. Following
// the cursor the first page returned must reach the rest of the window: the
// cursor travels untouched instead of being decoded as a legacy selection
// cursor or re-paged around.
func TestWindowedHistoryFollowsReturnedContinuationWithTranslatedTypes(t *testing.T) {
	t.Parallel()
	content := conversationParams()
	window := appwire.ThreadWindowParams{TurnWindow: &appwire.ThreadTurnWindow{Latest: 1}}
	var seen []appwire.ThreadTurnsListParams
	list := func(_ context.Context, params appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
		seen = append(seen, params)
		if len(seen) == 1 {
			return appwire.ThreadTurnsListResponse{
				Data:       []appwire.Turn{{ID: "turn", ItemsView: appwire.TurnItemsViewFragment}},
				NextCursor: "window-continuation",
				Snapshot:   &appwire.SnapshotIdentity{Incarnation: "inc", Length: 205},
			}, nil
		}
		return appwire.ThreadTurnsListResponse{
			Data: []appwire.Turn{{ID: "turn-older", ItemsView: appwire.TurnItemsViewFragment}},
		}, nil
	}
	first, err := List(t.Context(), appwire.ThreadTurnsListParams{
		ThreadContentParams: content, Ref: "local:thread", ItemLimit: 1, ThreadWindowParams: window,
	}, list)
	if err != nil {
		t.Fatal(err)
	}
	if first.NextCursor == "" {
		t.Fatal("first windowed page returned no continuation to follow")
	}
	next, err := List(t.Context(), appwire.ThreadTurnsListParams{
		ThreadContentParams: content, Ref: "local:thread", Cursor: first.NextCursor, ItemLimit: 1, ThreadWindowParams: window,
	}, list)
	if err != nil {
		t.Fatalf("following the returned continuation: %v", err)
	}
	if len(seen) != 2 {
		t.Fatalf("windowed continuation calls = %d, want one page per request", len(seen))
	}
	if resumed := seen[1]; resumed.Cursor != first.NextCursor || resumed.Selection() != 0 || !slices.Contains(resumed.ItemTypes, "messages") || resumed.ItemLimit != 1 || resumed.TurnWindow == nil {
		t.Fatalf("windowed continuation request = %+v", resumed)
	}
	if len(next.Data) != 1 || next.Data[0].ID != "turn-older" || next.NextCursor != "" {
		t.Fatalf("windowed continuation page = %+v", next)
	}
}

// Only the coarse shape with an exact-type equivalent is translated. Any other
// coarse selection is refused before reaching the source, because a window has
// no second filter to apply it with.
func TestWindowedHistoryRefusesCoarseSelectionWithoutExactEquivalent(t *testing.T) {
	t.Parallel()
	no := false
	content := appwire.ThreadContentParams{IncludeConversation: &no}
	window := appwire.ThreadTurnWindow{Latest: 1}
	called := false
	read := func(context.Context, appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		called = true
		return appwire.ThreadReadResponse{}, nil
	}
	list := func(context.Context, appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
		called = true
		return appwire.ThreadTurnsListResponse{}, nil
	}
	cases := map[string]error{}
	_, cases["read"] = Read(t.Context(), appwire.ThreadReadParams{ThreadContentParams: content, Ref: "local:thread", IncludeTurns: true, TurnWindow: &window}, read, list)
	_, cases["list"] = List(t.Context(), appwire.ThreadTurnsListParams{ThreadContentParams: content, Ref: "local:thread", Cursor: "window-continuation", TurnWindow: &window}, list)
	for name, err := range cases {
		wire, ok := errors.AsType[appwire.WireError](err)
		data, hasData := appwire.ErrorDataOf(wire.Data)
		if !ok || !hasData || data.EvenerErrorInfo != appwire.ErrorInvalidParams {
			t.Fatalf("%s windowed coarse selection = %v, want a typed invalid-params refusal", name, err)
		}
	}
	if called {
		t.Fatal("refused windowed selection reached the source")
	}
}

func TestSelectedHistoryDefaultAndMetadataReadsDoNoExtraPaging(t *testing.T) {
	t.Parallel()
	f := fixtureHistory()
	p := appwire.ThreadReadParams{IncludeTurns: true, ItemLimit: 3}
	want, err := f.read(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Read(t.Context(), p, f.read, f.list)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(got)
	b, _ := json.Marshal(want)
	if !bytes.Equal(a, b) || f.lists != 0 {
		t.Fatal("default response changed")
	}
	p.IncludeTurns = false
	p.ThreadContentParams = conversationParams()
	_, err = Read(t.Context(), p, f.read, f.list)
	if err != nil {
		t.Fatal(err)
	}
	if f.lists != 0 {
		t.Fatal("metadata-only read fetched history")
	}
}

func TestSelectedHistoryCancellationAndNoProgress(t *testing.T) {
	t.Parallel()
	f := fixtureHistory()
	p := appwire.ThreadReadParams{ThreadContentParams: conversationParams(), IncludeTurns: true, ItemLimit: 8}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := Read(ctx, p, f.read, f.list)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled read: %v", err)
	}
	if f.reads != 0 {
		t.Fatal("canceled read reached source")
	}
	_, err = Read(t.Context(), p, f.read, func(context.Context, appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
		return f.page(nil, 40)
	})
	if err == nil {
		t.Fatal("non-progressing source accepted")
	}
}

func TestSelectedHistoryPreservesChangesOutsideSelectedWindow(t *testing.T) {
	t.Parallel()
	f := fixtureHistory()
	p := appwire.ThreadReadParams{ThreadContentParams: conversationParams(), Ref: "local:thread", IncludeTurns: true, ItemLimit: 1}
	read := func(ctx context.Context, p appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		r, err := f.read(ctx, p)
		r.Changes = &appwire.HistoryChanges{Items: []appwire.ThreadItem{f.candidates[20].Item, f.candidates[21].Item}}
		return r, err
	}
	r, err := Read(t.Context(), p, read, f.list)
	if err != nil {
		t.Fatal(err)
	}
	var changed []string
	for _, item := range r.Changes.Items {
		changed = append(changed, item.ID)
	}
	// 181 was in the source's forty-item window, so the source omitted it
	// from Changes. The selected one-item window must not silently drop it.
	if !reflect.DeepEqual(changed, []string{"21", "181"}) {
		t.Fatalf("changes=%v", changed)
	}
}

func TestSelectedHistoryByteLimitPagesDroppedItemExactlyOnce(t *testing.T) {
	t.Parallel()
	f := fixtureHistory()
	for i := range f.candidates {
		f.candidates[i].Item.Type = "agentMessage"
		f.candidates[i].Item.Text = strings.Repeat("x", 600000)
	}
	p := appwire.ThreadReadParams{ThreadContentParams: conversationParams(), Ref: "local:thread", IncludeTurns: true, ItemLimit: 3}
	r, err := Read(t.Context(), p, f.read, f.list)
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(r.Thread.Turns); !reflect.DeepEqual(got, []string{"205"}) {
		t.Fatalf("byte-limited page=%v", got)
	}
	page, err := List(t.Context(), appwire.ThreadTurnsListParams{ThreadContentParams: p.ThreadContentParams, Ref: p.Ref, Cursor: r.OlderCursor, ItemLimit: 1}, f.list)
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(page.Data); !reflect.DeepEqual(got, []string{"204"}) {
		t.Fatalf("byte-limited backfill=%v", got)
	}
}

func TestSelectedHistoryPreservesTurnChangesOutsideSelectedWindow(t *testing.T) {
	t.Parallel()
	f := fixtureHistory()
	for i := range f.candidates {
		id := fmt.Sprintf("turn-%d", i/20)
		f.candidates[i].TurnID = id
		f.candidates[i].Turn = appwire.Turn{ID: id, Status: appwire.TurnStatusCompleted, Version: 206, Usage: &appwire.EvenerUsage{InputTokens: 42}}
		f.candidates[i].Item.TurnID = id
	}
	read := func(ctx context.Context, p appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		r, err := f.read(ctx, p)
		r.Changes = &appwire.HistoryChanges{}
		return r, err
	}
	r, err := Read(t.Context(), appwire.ThreadReadParams{ThreadContentParams: conversationParams(), Ref: "local:thread", IncludeTurns: true, ItemLimit: 1}, read, f.list)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Thread.Turns) != 1 || r.Thread.Turns[0].ID != "turn-10" {
		t.Fatal("latest selected turn changed")
	}
	if len(r.Changes.Turns) != 2 {
		t.Fatalf("dropped turn scalar updates=%d want=2", len(r.Changes.Turns))
	}
	for i, turn := range r.Changes.Turns {
		if turn.ID != fmt.Sprintf("turn-%d", i+8) || turn.Status != appwire.TurnStatusCompleted || turn.Version != 206 || turn.Usage == nil || turn.Usage.InputTokens != 42 || len(turn.Items) != 0 {
			t.Fatalf("incorrect dropped turn scalar update: %+v", turn)
		}
	}
}

func TestSelectedHistoryRefusesChangedSourceIdentity(t *testing.T) {
	t.Parallel()
	f := fixtureHistory()
	p := appwire.ThreadReadParams{ThreadContentParams: conversationParams(), Ref: "local:thread", IncludeTurns: true, ItemLimit: 4}
	list := func(ctx context.Context, p appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
		r, err := f.list(ctx, p)
		r.Snapshot.Incarnation = "replacement"
		return r, err
	}
	_, err := Read(t.Context(), p, f.read, list)
	if _, ok := errors.AsType[appwire.WireError](err); !ok {
		t.Fatalf("mixed incarnations accepted: %v", err)
	}
}

func TestSelectedHistoryAdvancesAcrossSubPositions(t *testing.T) {
	t.Parallel()
	f := fixtureHistory()
	for i := range f.candidates {
		p := appwire.ThreadItemPosition{Entry: 1, Item: 0, Sub: uint32(i)}
		f.candidates[i].Position = p
		f.candidates[i].Item.Position = &p
	}
	r, err := Read(t.Context(), appwire.ThreadReadParams{ThreadContentParams: conversationParams(), IncludeTurns: true, ItemLimit: 4}, f.read, f.list)
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(r.Thread.Turns); !reflect.DeepEqual(got, []string{"141", "161", "181", "201"}) {
		t.Fatalf("sub-position page=%v", got)
	}
}

func TestSelectedHistoryContinuationFencesTargetAndLifetime(t *testing.T) {
	for _, change := range []string{"ref", "thread-id", "boot", "epoch", "snapshot"} {
		t.Run(change, func(t *testing.T) {
			f := fixtureHistory()
			params := appwire.ThreadReadParams{ThreadContentParams: conversationParams(), Ref: "local:thread", ThreadID: "thread", IncludeTurns: true, ItemLimit: 2}
			read, err := Read(t.Context(), params, f.read, f.list)
			if err != nil {
				t.Fatal(err)
			}
			older := appwire.ThreadTurnsListParams{ThreadContentParams: params.ThreadContentParams, Ref: params.Ref, ThreadID: params.ThreadID, Cursor: read.OlderCursor, ItemLimit: 2}
			if change == "ref" {
				older.Ref = "another:thread"
			}
			if change == "thread-id" {
				older.ThreadID = "another"
			}
			_, err = List(t.Context(), older, func(ctx context.Context, p appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
				page, err := f.list(ctx, p)
				switch change {
				case "boot":
					page.BootGeneration = "8"
				case "epoch":
					page.Epoch++
				case "snapshot":
					page.Snapshot.Incarnation = "replacement"
				}
				return page, err
			})
			wire, ok := errors.AsType[appwire.WireError](err)
			data, hasData := appwire.ErrorDataOf(wire.Data)
			if !ok || !hasData || data.EvenerErrorInfo != appwire.ErrorTranscriptItemCursorStale {
				t.Fatalf("changed %s returned %v, want a stale cursor", change, err)
			}
		})
	}
}

func TestSelectedHistoryContinuationAllowsAppendAndBefore(t *testing.T) {
	f := fixtureHistory()
	params := appwire.ThreadReadParams{ThreadContentParams: conversationParams(), Ref: "local:thread", IncludeTurns: true, ItemLimit: 2}
	read, err := Read(t.Context(), params, f.read, f.list)
	if err != nil {
		t.Fatal(err)
	}
	before := appwire.ThreadItemPosition{Entry: 141}
	page, err := List(t.Context(), appwire.ThreadTurnsListParams{ThreadContentParams: params.ThreadContentParams, Ref: params.Ref, Cursor: read.OlderCursor, Before: &before, ItemLimit: 2}, func(ctx context.Context, p appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
		page, err := f.list(ctx, p)
		page.Snapshot.Length++
		return page, err
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(page.Data); !reflect.DeepEqual(got, []string{"101", "121"}) {
		t.Fatalf("before override after append=%v", got)
	}
}

// TestSelectedHistoryOmitsCallListsBeforeDroppingAnItem pins the content-filtered
// fitter's budget order: a selected window whose call lists alone push the page
// over 1 MiB is served with the lists omitted, not with its oldest message
// dropped (#6323). Dropping an item costs the reader a message and an extra
// continuation, which is a worse trade than losing optional metadata.
func TestSelectedHistoryOmitsCallListsBeforeDroppingAnItem(t *testing.T) {
	t.Parallel()
	f := fixtureHistory()
	// Two replies whose bodies fit the page together, with a call list that
	// does not. Both directions are measured below, so a fixture that fits
	// either way cannot make this test pass vacuously.
	for i := range f.candidates {
		f.candidates[i].Item.Type = "agentMessage"
		f.candidates[i].Item.Text = strings.Repeat("x", 200000)
	}
	const replies = 2
	calls := make([]appwire.PendingAskCall, 0, 8000)
	for i := range 8000 {
		calls = append(calls, appwire.PendingAskCall{TurnID: "turn", CallID: fmt.Sprintf("call-%0*d", 80, i)})
	}
	last := len(f.candidates) - 1
	stamped := f.candidates[last].Item
	stamped.Observation = &appwire.SessionObservationMetadata{
		ResolvedAskCalls:       calls,
		ResolvedAskLegacyCount: 3,
	}
	bodies, err := json.Marshal([]appwire.ThreadItem{f.candidates[last-1].Item, f.candidates[last].Item})
	if err != nil {
		t.Fatal(err)
	}
	withCalls, err := json.Marshal([]appwire.ThreadItem{f.candidates[last-1].Item, stamped})
	if err != nil {
		t.Fatal(err)
	}
	if len(bodies) > pageContentBytes {
		t.Fatalf("fixture bodies alone are %d bytes, over the %d-byte budget: the page would drop a message for its bodies", len(bodies), pageContentBytes)
	}
	if len(withCalls) <= pageContentBytes {
		t.Fatalf("fixture with the call list is %d bytes, within the %d-byte budget: it never exercises the omission", len(withCalls), pageContentBytes)
	}
	f.candidates[last].Item = stamped
	params := appwire.ThreadReadParams{ThreadContentParams: conversationParams(), Ref: "local:thread", IncludeTurns: true, ItemLimit: replies}
	r, err := Read(t.Context(), params, f.read, f.list)
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(r.Thread.Turns); !reflect.DeepEqual(got, []string{"204", "205"}) {
		t.Fatalf("served replies=%v, want both selected replies: the page must omit the call list rather than drop a message", got)
	}
	var served *appwire.ThreadItem
	for turnIndex := range r.Thread.Turns {
		for itemIndex := range r.Thread.Turns[turnIndex].Items {
			if item := r.Thread.Turns[turnIndex].Items[itemIndex]; item.ID == "205" {
				served = &item
			}
		}
	}
	if served == nil {
		t.Fatalf("served page dropped the stamped reply 205: %v", ids(r.Thread.Turns))
	}
	observation := served.Observation
	if observation == nil {
		t.Fatal("served reply lost its observation, which carries the turn links")
	}
	if len(observation.ResolvedAskCalls) != 0 {
		t.Fatalf("served reply kept %d call-list entries: the over-budget page should have omitted them", len(observation.ResolvedAskCalls))
	}
	if observation.ResolvedAskLegacyCount != 3 {
		t.Fatalf("legacy count=%d, want 3: omitting the call list must keep the count", observation.ResolvedAskLegacyCount)
	}
	if served.Text == "" {
		t.Fatal("served reply lost its text")
	}
	encoded, err := json.Marshal(r.Thread.Turns)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) > pageContentBytes {
		t.Fatalf("served page=%d bytes, over the %d-byte content budget", len(encoded), pageContentBytes)
	}
	// The canonical fixture item keeps its full stamp: bounding a read must not
	// rewrite the projection other reads serve.
	canonical := f.candidates[last].Item.Observation
	if canonical == nil || len(canonical.ResolvedAskCalls) != len(calls) {
		t.Fatalf("canonical item lost its call list: %+v", canonical)
	}
}

// TestSelectedHistoryOmitsCallListsOnCorrectionRows pins the other half of the
// fit: correction rows ride the same response as the window but are appended
// after fill measured it, so their call lists are the one place optional
// metadata could still push a response past the budget (#6323). The rows, their
// bodies, turn links and legacy counts all survive; only the lists go.
func TestSelectedHistoryOmitsCallListsOnCorrectionRows(t *testing.T) {
	t.Parallel()
	f := fixtureHistory()
	// Small bodies everywhere: Read also appends out-of-window rows, so if the
	// bodies were large the response would overflow for reasons omission cannot
	// address, and the test would not exercise the call list at all.
	for i := range f.candidates {
		f.candidates[i].Item.Type = "agentMessage"
		f.candidates[i].Item.Text = strings.Repeat("x", 64)
	}
	const replies = 2
	// The list alone exceeds the budget, so the response overflows only while
	// it is present.
	calls := make([]appwire.PendingAskCall, 0, 16000)
	for i := range 16000 {
		calls = append(calls, appwire.PendingAskCall{TurnID: "turn", CallID: fmt.Sprintf("call-%0*d", 80, i)})
	}
	// A correction row outside the selected window, carrying that call list.
	correction := f.candidates[0].Item
	correction.Observation = &appwire.SessionObservationMetadata{
		ResolvedAskCalls:       calls,
		ResolvedAskLegacyCount: 4,
		AnswerToTurnIDs:        []string{"turn"},
	}
	read := func(ctx context.Context, p appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		r, err := f.read(ctx, p)
		r.Changes = &appwire.HistoryChanges{Items: []appwire.ThreadItem{correction}}
		return r, err
	}
	params := appwire.ThreadReadParams{ThreadContentParams: conversationParams(), Ref: "local:thread", IncludeTurns: true, ItemLimit: replies}
	r, err := Read(t.Context(), params, read, f.list)
	if err != nil {
		t.Fatal(err)
	}
	if r.Changes == nil {
		t.Fatal("response dropped its changes")
	}
	// Read also appends selected rows that fell outside the served window, so
	// locate the injected row by identity rather than by position.
	row := -1
	for i := range r.Changes.Items {
		if r.Changes.Items[i].ID == correction.ID {
			row = i
			break
		}
	}
	if row < 0 {
		t.Fatalf("correction row %q was dropped from changes: %d rows kept", correction.ID, len(r.Changes.Items))
	}
	observation := r.Changes.Items[row].Observation
	if observation == nil {
		t.Fatal("correction row lost its observation, which carries the turn links")
	}
	if len(observation.ResolvedAskCalls) != 0 {
		t.Fatalf("correction row kept %d call-list entries: the over-budget response should have omitted them", len(observation.ResolvedAskCalls))
	}
	if observation.ResolvedAskLegacyCount != 4 {
		t.Fatalf("correction legacy count=%d, want 4", observation.ResolvedAskLegacyCount)
	}
	if got, want := observation.AnswerToTurnIDs, []string{"turn"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("correction turn links=%v, want %v", got, want)
	}
	if r.Changes.Items[row].Text == "" {
		t.Fatal("correction row lost its body")
	}
	encoded, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) > pageContentBytes {
		t.Fatalf("completed response=%d bytes, over the %d-byte budget", len(encoded), pageContentBytes)
	}
	if got := len(correction.Observation.ResolvedAskCalls); got != len(calls) {
		t.Fatalf("canonical correction row lost its call list: %d of %d", got, len(calls))
	}
}

// messageFixture is n agent messages, one per transcript entry, so a selected
// page can exceed the legacy 40-item cap.
func messageFixture(n int) *historyFixture {
	f := &historyFixture{}
	for i := 1; i <= n; i++ {
		position := appwire.ThreadItemPosition{Entry: uint64(i)}
		f.candidates = append(f.candidates, appitempaging.TranscriptItemCandidate{
			TurnID:   "turn",
			Turn:     appwire.Turn{ID: "turn"},
			Position: position,
			Item:     appwire.ThreadItem{Type: "agentMessage", ID: strconv.Itoa(i), TranscriptKey: strconv.Itoa(i), Position: &position, TurnID: "turn", Text: strconv.Itoa(i)},
		})
	}
	return f
}

// A full or fragment view accepts up to TranscriptItemPageMax, and the fill
// loop must normalize the request with that view's bound instead of the
// legacy 40-item cap.
func TestFullViewFillAcceptsItsLargerPageLimit(t *testing.T) {
	t.Parallel()
	f := messageFixture(220)
	r, err := Read(t.Context(), appwire.ThreadReadParams{
		ThreadContentParams: conversationParams(),
		Ref:                 "local:thread",
		IncludeTurns:        true,
		ItemsView:           string(appwire.TurnItemsViewFull),
		ItemLimit:           appwire.TranscriptItemPageMax,
	}, f.read, f.list)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(ids(r.Thread.Turns)); got != appwire.TranscriptItemPageMax {
		t.Fatalf("full view served %d items, want %d", got, appwire.TranscriptItemPageMax)
	}
}

// An outline read passes its view, held snapshot, delta flags and changes
// through untouched: outline incarnations are the source's, never bound to a
// content selection with a content1: prefix.
func TestOutlineReadPassesDeltaFlagsThrough(t *testing.T) {
	t.Parallel()
	held := &appwire.SnapshotIdentity{Incarnation: "inc", Length: 4}
	changes := &appwire.HistoryChanges{Items: []appwire.ThreadItem{{Type: "userMessage", ID: "item_1", TranscriptKey: "item_1"}}}
	var got appwire.ThreadReadParams
	read := func(_ context.Context, p appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		got = p
		return appwire.ThreadReadResponse{
			Thread:            appwire.Thread{ID: "thread"},
			Snapshot:          &appwire.SnapshotIdentity{Incarnation: "inc", Length: 5},
			DeltaOnly:         true,
			Changes:           changes,
			RequestGeneration: 9,
		}, nil
	}
	list := func(context.Context, appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
		t.Fatal("outline read must not fill from list")
		return appwire.ThreadTurnsListResponse{}, nil
	}
	r, err := Read(t.Context(), appwire.ThreadReadParams{
		Ref:               "local:thread",
		IncludeTurns:      true,
		ItemsView:         appwire.ItemsViewOutline,
		ItemLimit:         appwire.OutlineTranscriptItemPageMax,
		HeldSnapshot:      held,
		RequestGeneration: 9,
	}, read, list)
	if err != nil {
		t.Fatal(err)
	}
	if got.HeldSnapshot == nil || got.HeldSnapshot.Incarnation != "inc" {
		t.Fatalf("outline held snapshot sent to source = %+v, want the source incarnation", got.HeldSnapshot)
	}
	if got.ItemLimit != appwire.OutlineTranscriptItemPageMax {
		t.Fatalf("outline item limit sent to source = %d, want %d", got.ItemLimit, appwire.OutlineTranscriptItemPageMax)
	}
	if !r.DeltaOnly || r.ReplacedHeldHistory || r.Changes != changes || r.Thread.Turns != nil {
		t.Fatalf("outline delta was not passed through: %+v", r)
	}
	if r.RequestGeneration != 9 {
		t.Fatalf("request generation = %d, want 9", r.RequestGeneration)
	}
}

// An outline turns/list passes its view and limit through and returns the
// source page without the selection fill.
func TestOutlineListPassesViewAndLimitThrough(t *testing.T) {
	t.Parallel()
	before := appwire.ThreadItemPosition{Entry: 4}
	var got appwire.ThreadTurnsListParams
	list := func(_ context.Context, p appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
		got = p
		return appwire.ThreadTurnsListResponse{Data: []appwire.Turn{{ID: "turn", ItemsView: appwire.TurnItemsViewFragment}}}, nil
	}
	page, err := List(t.Context(), appwire.ThreadTurnsListParams{
		Ref:       "local:thread",
		ItemsView: appwire.ItemsViewOutline,
		ItemLimit: appwire.OutlineTranscriptItemPageMax,
		Before:    &before,
	}, list)
	if err != nil {
		t.Fatal(err)
	}
	if got.ItemsView != appwire.ItemsViewOutline || got.ItemLimit != appwire.OutlineTranscriptItemPageMax {
		t.Fatalf("outline list source params = view %q limit %d, want outline %d", got.ItemsView, got.ItemLimit, appwire.OutlineTranscriptItemPageMax)
	}
	if got.Before == nil || *got.Before != before {
		t.Fatalf("outline list before = %+v, want %+v", got.Before, before)
	}
	if len(page.Data) != 1 {
		t.Fatalf("outline list served %d turns, want 1", len(page.Data))
	}
}

func TestConversationReadIncludesPublishedDisplay(t *testing.T) {
	f := fixtureHistory()
	item := &f.candidates[len(f.candidates)-1].Item
	item.ToolName = "display_html"
	item.Status = appwire.TurnStatusCompleted
	item.Raw = json.RawMessage(`{"version":1,"display_id":"id","snapshot_ref":"html:id","path":"a.html","blob_oid":"oid","size_bytes":0}`)
	r, err := Read(t.Context(), appwire.ThreadReadParams{ThreadContentParams: conversationParams(), Ref: "local:thread", IncludeTurns: true, ItemLimit: 1}, f.read, f.list)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Thread.Turns) != 1 || len(r.Thread.Turns[0].Items) != 1 {
		t.Fatalf("turns = %+v", r.Thread.Turns)
	}
	got := r.Thread.Turns[0].Items[0]
	if string(got.Raw) != string(item.Raw) || got.Output != "" || got.Text != "" || got.ID != item.ID {
		t.Fatalf("display = %+v", got)
	}
}
