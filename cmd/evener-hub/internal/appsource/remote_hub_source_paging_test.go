package appsource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appitempaging"
)

// itemPageWithPositions builds one item-mode turn fragment carrying the given
// entry positions, optionally naming a remote continuation cursor.
func itemPageWithPositions(cursor string, entries ...uint64) appwire.ThreadTurnsListResponse {
	items := make([]appwire.ThreadItem, 0, len(entries))
	for index, entry := range entries {
		items = append(items, appwire.ThreadItem{
			Type:          "text",
			ID:            fmt.Sprintf("item-%d", index),
			TranscriptKey: fmt.Sprintf("key-%d", index),
			Position:      &appwire.ThreadItemPosition{Entry: entry},
		})
	}
	return appwire.ThreadTurnsListResponse{
		Data:       []appwire.Turn{{ID: "turn-1", Items: items}},
		NextCursor: cursor,
	}
}

// itemPageWithCursor builds one item-mode turn page carrying a positioned item.
func itemPageWithCursor(entry uint64, cursor string) appwire.ThreadTurnsListResponse {
	return appwire.ThreadTurnsListResponse{
		Data: []appwire.Turn{{
			ID: "turn-1",
			Items: []appwire.ThreadItem{{
				Type:          "text",
				ID:            "item-1",
				TranscriptKey: "key-1",
				Position:      &appwire.ThreadItemPosition{Entry: entry},
			}},
		}},
		NextCursor: cursor,
	}
}

// remoteCursorIdentity is the remote hub's own item-cursor identity in these
// fixtures. A real remote hub mints the cursors it returns from its own identity
// for the thread (cmd/evener-hub's packedOlderCursor and apptranscript's item
// windows), never from the controller's.
func remoteCursorIdentity() appitempaging.CursorIdentity {
	return appitempaging.CursorIdentity{
		ThreadRef:         "local:t1",
		Incarnation:       "remote-incarnation-1",
		ProjectionVersion: 1,
	}
}

func remoteItemCursor(t *testing.T, entry uint64) string {
	t.Helper()
	return remoteItemCursorAt(t, appwire.ThreadItemPosition{Entry: entry})
}

// remoteItemCursorAt mints a remote cursor at an explicit position, for a page
// that starts inside an entry rather than at its first item.
func remoteItemCursorAt(t *testing.T, position appwire.ThreadItemPosition) string {
	t.Helper()
	cursor, err := appitempaging.EncodeCursor(remoteCursorIdentity(), position)
	if err != nil {
		t.Fatalf("encode remote cursor: %v", err)
	}
	return cursor
}

// remoteItemCursorFor mints a remote cursor under a named incarnation, so a test
// can hand back a cursor that does not belong to the page it arrived with.
func remoteItemCursorFor(t *testing.T, incarnation string, entry uint64) string {
	t.Helper()
	identity := remoteCursorIdentity()
	identity.Incarnation = incarnation
	cursor, err := appitempaging.EncodeCursor(identity, appwire.ThreadItemPosition{Entry: entry})
	if err != nil {
		t.Fatalf("encode remote cursor: %v", err)
	}
	return cursor
}

// remoteEntries returns the entry positions from..to, for building one item-mode
// page that covers a contiguous run of the transcript.
func remoteEntries(from, to uint64) []uint64 {
	entries := make([]uint64, 0, to-from+1)
	for entry := from; entry <= to; entry++ {
		entries = append(entries, entry)
	}
	return entries
}

// RemoteHubSource must own the item cursor identity the controller consumes,
// retaining the remote hub's own opaque cursor behind it so a long transcript
// can page instead of failing the packing step.
func TestRemoteHubSourceListItemCandidatesPaginates(t *testing.T) {
	second := remoteItemCursor(t, 10)
	source, calls := newScriptedRemote(t, "host", func(_ string, params json.RawMessage) scriptedReply {
		var remote appwire.ThreadTurnsListParams
		if err := json.Unmarshal(params, &remote); err != nil {
			t.Errorf("decode turns params: %v", err)
		}
		if remote.Cursor == "" {
			return scriptedReply{result: itemPageWithCursor(10, second)}
		}
		if remote.Cursor != second {
			t.Errorf("continuation cursor = %q, want the remote cursor %q", remote.Cursor, second)
		}
		return scriptedReply{result: itemPageWithCursor(5, "")}
	})

	first, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{Ref: "host:t1", ItemsView: "fragment"})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if first.Exhausted || first.Candidates.OlderCursor == "" {
		t.Fatalf("first page = %+v, want a live cursor", first)
	}
	if first.Identity.ThreadRef == "" || first.Identity.Incarnation == "" || first.Identity.ProjectionVersion == 0 {
		t.Fatalf("identity = %+v, want a complete controller-owned identity", first.Identity)
	}
	before, err := appitempaging.DecodeCursor(first.Candidates.OlderCursor, first.Identity)
	if err != nil {
		t.Fatalf("decode first cursor: %v", err)
	}
	if before != first.Candidates.Candidates[0].Position {
		t.Fatalf("cursor boundary = %+v, want %+v", before, first.Candidates.Candidates[0].Position)
	}

	continuation, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref:       "host:t1",
		Cursor:    first.Candidates.OlderCursor,
		ItemsView: "fragment",
	})
	if err != nil {
		t.Fatalf("second page: %v", err)
	}
	if !continuation.Exhausted || continuation.Candidates.OlderCursor != "" {
		t.Fatalf("second page = %+v, want an exhausted page with no cursor", continuation)
	}
	if len(calls()) == 0 {
		t.Fatal("no remote turn list call recorded")
	}
	last := lastMethodCall(t, calls(), appwire.MethodThreadTurnsList)
	var advanced appwire.ThreadTurnsListParams
	if err := json.Unmarshal(last, &advanced); err != nil {
		t.Fatalf("decode continuation params: %v", err)
	}
	if advanced.Cursor != second {
		t.Fatalf("continuation remote cursor = %q, want %q", advanced.Cursor, second)
	}
}

// The read path mints the same controller-owned identity from the read
// response's OlderCursor so a thread/read page can be continued through
// thread/turns/list.
func TestRemoteHubSourceItemCandidatesFromReadPaginates(t *testing.T) {
	source := NewRemoteHubSource("host", nil, nil)
	response := appwire.ThreadReadResponse{
		Thread:      appwire.Thread{Turns: itemPageWithCursor(10, "").Data},
		OlderCursor: remoteItemCursor(t, 10),
	}
	result, err := source.ItemCandidatesFromRead(context.Background(), appwire.ThreadReadParams{Ref: "host:t1"}, response)
	if err != nil {
		t.Fatalf("ItemCandidatesFromRead: %v", err)
	}
	if result.Exhausted || result.Candidates.OlderCursor == "" {
		t.Fatalf("result = %+v, want a live cursor", result)
	}
	if _, err := appitempaging.DecodeCursor(result.Candidates.OlderCursor, result.Identity); err != nil {
		t.Fatalf("decode read cursor: %v", err)
	}
}

// remoteWithoutBefore is the answer of a remote hub that cannot page by a bare
// boundary, which leaves a complete retained window to answer its own
// continuations.
func remoteWithoutBefore() scriptedReply {
	return scriptedReply{wireErr: &appwire.WireError{Code: appwire.CodeInvalidParams, Message: "refused"}}
}

// completeItemPageHandler answers every turns/list with the same complete
// three-item page, and fails a request that names a continuation cursor: a
// complete page's continuation never reaches the remote.
func completeItemPageHandler(t *testing.T) func(string, json.RawMessage) scriptedReply {
	t.Helper()
	return func(_ string, params json.RawMessage) scriptedReply {
		var remote appwire.ThreadTurnsListParams
		if err := json.Unmarshal(params, &remote); err != nil {
			t.Errorf("decode turns params: %v", err)
		}
		if remote.Cursor != "" {
			t.Errorf("complete-page continuation reached the remote with cursor %q", remote.Cursor)
		}
		return scriptedReply{result: itemPageWithPositions("", 1, 2, 3)}
	}
}

// completePageDroppedBoundaryCursor reads the complete page source serves and
// mints the controller cursor the hub's packer would mint at the retained
// boundary after dropping the oldest selected item.
func completePageDroppedBoundaryCursor(t *testing.T, source *RemoteHubSource) string {
	t.Helper()
	first, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{Ref: "host:t1", ItemsView: "fragment"})
	if err != nil {
		t.Fatalf("complete first page: %v", err)
	}
	if !first.Exhausted || first.Candidates.OlderCursor != "" {
		t.Fatalf("complete first page = %+v, want exhaustion with no cursor", first)
	}
	cursor, err := appitempaging.EncodeCursor(first.Identity, first.Candidates.Candidates[1].Position)
	if err != nil {
		t.Fatalf("encode dropped-boundary cursor: %v", err)
	}
	return cursor
}

// assertCompletePageContinuation continues cursor and asserts it serves the
// dropped oldest item and is exhausted.
func assertCompletePageContinuation(t *testing.T, source *RemoteHubSource, cursor string) {
	t.Helper()
	continuation, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref:       "host:t1",
		Cursor:    cursor,
		ItemsView: "fragment",
	})
	if err != nil {
		t.Fatalf("complete-page continuation: %v", err)
	}
	if len(continuation.Candidates.Candidates) != 1 || continuation.Candidates.Candidates[0].Position.Entry != 1 {
		t.Fatalf("continuation candidates = %+v, want the dropped oldest item", continuation.Candidates.Candidates)
	}
	if !continuation.Exhausted || continuation.Candidates.OlderCursor != "" {
		t.Fatalf("continuation = %+v, want exhaustion after the retained page", continuation)
	}
}

// An incomplete page still needs its host: the continuation forwards the
// retained remote cursor, so a detached host reports the typed unavailable
// error instead of a page, and the fallback dialer never runs.
func TestRemoteHubSourceIncompletePageContinuationWhileDetachedIsUnavailable(t *testing.T) {
	remoteCursor := remoteItemCursor(t, 8)
	client, _ := newScriptedClient(t, func(string, json.RawMessage) scriptedReply {
		return scriptedReply{result: itemPageWithPositions(remoteCursor, 8, 9)}
	})
	attached := true
	var dials atomic.Int64
	source := NewRemoteHubSource("host", nil, func(context.Context, string) (*appwire.Client, error) {
		dials.Add(1)
		return nil, errors.New("the fallback dialer must not run")
	})
	source.SetHostClientIfAttached(func(string) (*appwire.Client, bool) {
		if !attached {
			return nil, false
		}
		return client, true
	})

	first, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{Ref: "host:t1", ItemsView: "fragment"})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if first.Exhausted || first.Candidates.OlderCursor == "" {
		t.Fatalf("first page = %+v, want a continuation cursor", first)
	}
	attached = false

	_, err = source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref:       "host:t1",
		Cursor:    first.Candidates.OlderCursor,
		ItemsView: "fragment",
	})
	assertSessionUnavailableForHost(t, "detached incomplete-page continuation", "host", err)
	if got := dials.Load(); got != 0 {
		t.Fatalf("fallback dialer ran %d times, want 0", got)
	}
}

// A complete item page retained for one view does not answer an outline
// continuation: the outline projection is stateless, so its cursor is
// resolved on the attachment, never against the retained item window.
func TestRemoteHubSourceOutlineContinuationIgnoresRetainedCompletePage(t *testing.T) {
	source, calls := newScriptedRemote(t, "host", completeItemPageHandler(t))
	cursor := completePageDroppedBoundaryCursor(t, source)

	if _, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref:       "host:t1",
		Cursor:    cursor,
		ItemsView: appwire.ItemsViewOutline,
	}); !appwire.IsOutlineUnsupported(err) {
		t.Fatalf("outline continuation = %v, want outline unsupported", err)
	}
	if sent := wireCalls(calls()); len(sent) != 1 || sent[0].method != appwire.MethodThreadTurnsList {
		t.Fatalf("wire calls = %+v, want the first page's turns/list only", sent)
	}
}

// A remote page the hub returned in full can still be continued: the hub's size
// packer mints a cursor from the returned identity when it drops the oldest
// selected items, and that continuation must be answered instead of failing as
// stale.
func TestRemoteHubSourceCompletePageContinuationIsAnswered(t *testing.T) {
	source, _ := newScriptedRemote(t, "host", completeItemPageHandler(t))
	cursor := completePageDroppedBoundaryCursor(t, source)
	assertCompletePageContinuation(t, source, cursor)
}

// A complete page can be answered from the retained window alone, so its
// continuation keeps working after the host detaches: the page was already read
// and nothing about serving it needs a connection.
func TestRemoteHubSourceCompletePageContinuationServedWhileDetached(t *testing.T) {
	client, calls := newScriptedClient(t, completeItemPageHandler(t))
	attached := true
	source := NewRemoteHubSource("host", nil, func(context.Context, string) (*appwire.Client, error) {
		t.Error("a retained complete page must not dial its host")
		return nil, errors.New("unreachable")
	})
	source.SetHostClientIfAttached(func(string) (*appwire.Client, bool) {
		if !attached {
			return nil, false
		}
		return client, true
	})

	cursor := completePageDroppedBoundaryCursor(t, source)
	attached = false
	assertCompletePageContinuation(t, source, cursor)
	if sent := wireCalls(calls()); len(sent) != 1 || sent[0].method != appwire.MethodThreadTurnsList {
		t.Fatalf("wire calls = %+v, want the first page's turns/list only", sent)
	}
}

// A fresh read of a thread whose transcript did not shrink must reuse the
// retained controller incarnation, so a cursor minted before the read still
// decodes afterwards. An untouched or appended transcript is compatible; a page
// that starts before the retained head is a rewrite and rotates the identity.
func TestRemoteHubSourceReusesIdentityWhileTranscriptDoesNotShrink(t *testing.T) {
	// The hub mints its page cursor at the page's oldest item (entry 8 here), not
	// at its newest: a cursor naming any other position is refused before it is
	// retained.
	remoteCursor := remoteItemCursor(t, 8)
	source, _ := newScriptedRemote(t, "host", func(_ string, _ json.RawMessage) scriptedReply {
		return scriptedReply{result: itemPageWithPositions(remoteCursor, 8, 10)}
	})

	first, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{Ref: "host:t1", ItemsView: "fragment"})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if first.Candidates.OlderCursor == "" {
		t.Fatalf("first page = %+v, want a live cursor", first)
	}

	// An unchanged re-read (same newest position) keeps the incarnation.
	unchanged, err := source.ItemCandidatesFromRead(context.Background(), appwire.ThreadReadParams{Ref: "host:t1"}, appwire.ThreadReadResponse{
		Thread:      appwire.Thread{Turns: itemPageWithPositions("", 8, 10).Data},
		OlderCursor: remoteCursor,
	})
	if err != nil {
		t.Fatalf("unchanged read: %v", err)
	}
	if unchanged.Identity != first.Identity {
		t.Fatalf("unchanged read identity = %+v, want the retained %+v", unchanged.Identity, first.Identity)
	}
	if _, err := appitempaging.DecodeCursor(first.Candidates.OlderCursor, unchanged.Identity); err != nil {
		t.Fatalf("cursor from before the re-read no longer decodes: %v", err)
	}

	// An append (newer head) is compatible too, so live clients keep paging.
	appended, err := source.ItemCandidatesFromRead(context.Background(), appwire.ThreadReadParams{Ref: "host:t1"}, appwire.ThreadReadResponse{
		Thread:      appwire.Thread{Turns: itemPageWithPositions("", 11).Data},
		OlderCursor: remoteItemCursor(t, 11),
	})
	if err != nil {
		t.Fatalf("appended read: %v", err)
	}
	if appended.Identity != first.Identity {
		t.Fatalf("appended read identity = %+v, want the retained %+v", appended.Identity, first.Identity)
	}

	// A page whose newest position precedes the retained head is a rewrite: the
	// incarnation rotates so outstanding cursors fail closed.
	divergent, err := source.ItemCandidatesFromRead(context.Background(), appwire.ThreadReadParams{Ref: "host:t1"}, appwire.ThreadReadResponse{
		Thread:      appwire.Thread{Turns: itemPageWithPositions("", 3).Data},
		OlderCursor: remoteItemCursor(t, 3),
	})
	if err != nil {
		t.Fatalf("divergent read: %v", err)
	}
	if divergent.Identity == first.Identity {
		t.Fatalf("divergent read kept identity %+v, want a fresh incarnation", divergent.Identity)
	}
}

// newConcurrentScriptedRemote answers each request on its own goroutine, unlike
// newScriptedRemote whose single receive loop serializes requests at the
// transport. It reports whether two non-initialize requests were ever in flight
// at the same time, so a caller can assert that the source serialized them.
// No SSH, no network, no host.
func newConcurrentScriptedRemote(t *testing.T, result any) (*RemoteHubSource, func() bool) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	server := appwire.NewStreamTransport(serverConn)

	var inFlight atomic.Int64
	var overlapped atomic.Bool
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			msg, err := server.Recv(ctx)
			if err != nil {
				return
			}
			if msg.Request == nil {
				continue
			}
			request := *msg.Request
			go func() {
				if request.Method == appwire.MethodInitialize {
					data, _ := json.Marshal(appwire.InitializeResponse{ProtocolVersion: appwire.ProtocolVersion, SourceID: "local"})
					_ = server.Send(ctx, appwire.ResponseMessage(request.ID, json.RawMessage(data)))
					return
				}
				if inFlight.Add(1) > 1 {
					overlapped.Store(true)
				}
				// Hold the request open long enough that a second unsynchronized
				// request for the same thread would definitely overlap it.
				time.Sleep(50 * time.Millisecond)
				inFlight.Add(-1)
				data, err := json.Marshal(result)
				if err != nil {
					return
				}
				_ = server.Send(ctx, appwire.ResponseMessage(request.ID, json.RawMessage(data)))
			}()
		}
	}()

	client := appwire.NewClient(appwire.NewStreamTransport(clientConn))
	client.Start(ctx)
	if _, err := client.Initialize(ctx, appwire.InitializeParams{}); err != nil {
		cancel()
		t.Fatalf("initialize scripted remote: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		_ = client.Close()
		<-done
	})
	source := NewRemoteHubSource("host", nil, func(context.Context, string) (*appwire.Client, error) {
		return client, nil
	})
	return source, overlapped.Load
}

// Concurrent item pages for the same remote thread must not interleave: the
// retained remote cursor and its controller identity are one read-modify-write
// unit, so the source serializes them per thread exactly as LocalDaemonSource
// does. Without the per-thread lock, two fresh pages race into the remote at the
// same time and one request's RebaseCursor/put can be applied to the other's
// retained state.
func TestRemoteHubSourceSerializesPerThreadItemPaging(t *testing.T) {
	cursor := remoteItemCursor(t, 10)
	source, overlapped := newConcurrentScriptedRemote(t, itemPageWithCursor(10, cursor))

	const workers = 4
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			<-start
			if _, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
				Ref:       "host:t1",
				ItemsView: "fragment",
			}); err != nil {
				t.Errorf("concurrent page: %v", err)
			}
		})
	}
	close(start)
	wg.Wait()

	if overlapped() {
		t.Fatal("two item pages for one remote thread reached the remote hub at once; per-thread paging must be serialized")
	}
}

// itemPageWithKeyedEntries builds an item-mode page whose transcript key is
// derived from the entry position, so pages fetched from one transcript stay
// distinguishable across pages (unlike itemPageWithPositions, whose keys are
// per-page ordinals).
func itemPageWithKeyedEntries(cursor string, entries ...uint64) appwire.ThreadTurnsListResponse {
	items := make([]appwire.ThreadItem, 0, len(entries))
	for _, entry := range entries {
		items = append(items, appwire.ThreadItem{
			Type:          "text",
			ID:            fmt.Sprintf("item-%d", entry),
			TranscriptKey: fmt.Sprintf("key-%d", entry),
			Position:      &appwire.ThreadItemPosition{Entry: entry},
		})
	}
	return appwire.ThreadTurnsListResponse{
		Data:       []appwire.Turn{{ID: "turn-1", Items: items}},
		NextCursor: cursor,
	}
}

// Replaying a cursor minted before the oldest page was reached must still be
// answered once the continuation runs out of older pages. The remote hub returns
// only a tail page per request, so a complete page is the oldest page, not the
// whole transcript: retaining only it would make SelectCandidates reject a
// boundary minted for a newer page as stale even though nothing changed. The
// source retains the whole observed window instead, so a retried or duplicated
// request is idempotent across every boundary it ever minted.
func TestRemoteHubSourceCompleteContinuationAnswersEarlierBoundaries(t *testing.T) {
	page1Cursor := remoteItemCursor(t, 10)
	page2Cursor := remoteItemCursor(t, 7)
	source, _ := newScriptedRemote(t, "host", func(_ string, params json.RawMessage) scriptedReply {
		var remote appwire.ThreadTurnsListParams
		if err := json.Unmarshal(params, &remote); err != nil {
			t.Errorf("decode turns params: %v", err)
		}
		if remote.Before != nil {
			return remoteWithoutBefore()
		}
		switch remote.Cursor {
		case "":
			return scriptedReply{result: itemPageWithKeyedEntries(page1Cursor, 10, 11, 12)}
		case page1Cursor:
			return scriptedReply{result: itemPageWithKeyedEntries(page2Cursor, 7, 8, 9)}
		case page2Cursor:
			return scriptedReply{result: itemPageWithKeyedEntries("", 4, 5, 6)}
		default:
			t.Errorf("unexpected remote cursor %q", remote.Cursor)
			return scriptedReply{result: appwire.ThreadTurnsListResponse{}}
		}
	})

	page1, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{Ref: "host:t1", ItemsView: "fragment"})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if page1.Candidates.OlderCursor == "" {
		t.Fatalf("first page = %+v, want a live cursor", page1)
	}
	page2, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Cursor: page1.Candidates.OlderCursor,
	})
	if err != nil {
		t.Fatalf("second page: %v", err)
	}
	if page2.Candidates.OlderCursor == "" {
		t.Fatalf("second page = %+v, want a live cursor", page2)
	}
	page3, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Cursor: page2.Candidates.OlderCursor,
	})
	if err != nil {
		t.Fatalf("third page: %v", err)
	}
	if !page3.Exhausted || page3.Candidates.OlderCursor != "" {
		t.Fatalf("third page = %+v, want exhaustion", page3)
	}

	replayed, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Cursor: page2.Candidates.OlderCursor,
	})
	if err != nil {
		t.Fatalf("replayed cursor: %v", err)
	}
	if len(replayed.Candidates.Candidates) != 3 || replayed.Candidates.Candidates[0].Position.Entry != 4 {
		t.Fatalf("replayed candidates = %+v, want the oldest page [4,5,6]", replayed.Candidates.Candidates)
	}
	if !replayed.Exhausted || replayed.Candidates.OlderCursor != "" {
		t.Fatalf("replayed page = %+v, want exhaustion", replayed)
	}

	// A before beside a cursor moves the cursor's boundary here too, not only
	// in the RPC handler that usually applies it first.
	boundary := page2.Candidates.Candidates[0].Position
	rebased, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Cursor: page1.Candidates.OlderCursor, Before: &boundary,
	})
	if err != nil {
		t.Fatalf("cursor with before: %v", err)
	}
	if len(rebased.Candidates.Candidates) != 3 || rebased.Candidates.Candidates[0].Position.Entry != 4 {
		t.Fatalf("cursor with before candidates = %+v, want the page before entry 7, [4,5,6]", rebased.Candidates.Candidates)
	}
}

// A fresh observation that re-reports an already-observed position with a
// different item is a rewrite even when the newest position is unchanged: the
// incarnation must rotate so cursors minted against the replaced history fail
// closed instead of being rebased onto the changed transcript.
func TestRemoteHubSourceRotatesIdentityWhenObservedItemRewritten(t *testing.T) {
	// Canonical for the [8,10] page below: the cursor names its oldest item.
	remoteCursor := remoteItemCursor(t, 8)
	source, _ := newScriptedRemote(t, "host", func(_ string, _ json.RawMessage) scriptedReply {
		return scriptedReply{result: itemPageWithKeyedEntries(remoteCursor, 8, 10)}
	})

	first, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{Ref: "host:t1", ItemsView: "fragment"})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if first.Candidates.OlderCursor == "" {
		t.Fatalf("first page = %+v, want a live cursor", first)
	}

	// The newest position (10) is unchanged, but the item at position 8 was
	// replaced, so the retained history is not demonstrably compatible.
	rewritten := appwire.ThreadReadResponse{
		Thread:      appwire.Thread{Turns: itemPageWithKeyedEntries("", 8, 10).Data},
		OlderCursor: remoteCursor,
	}
	rewritten.Thread.Turns[0].Items[0].TranscriptKey = "key-8-rewritten"
	result, err := source.ItemCandidatesFromRead(context.Background(), appwire.ThreadReadParams{Ref: "host:t1"}, rewritten)
	if err != nil {
		t.Fatalf("rewritten read: %v", err)
	}
	if result.Identity == first.Identity {
		t.Fatalf("rewritten read kept identity %+v, want a fresh incarnation", result.Identity)
	}
	if _, err := appitempaging.DecodeCursor(first.Candidates.OlderCursor, result.Identity); err == nil {
		t.Fatal("a cursor minted before the rewrite still decodes under the new incarnation")
	}
}

// An actively paged thread must not lose its retained continuation to a newer
// thread's insert; eviction reclaims the least recently committed continuation,
// matching itemSnapshotStateCache's MoveToFront-on-put.
func TestRemoteItemPagingCacheEvictsLeastRecentlyCommitted(t *testing.T) {
	var cache remoteItemPagingCache
	for index := range remoteItemPagingCapacity {
		cache.put(fmt.Sprintf("k%02d", index), remoteItemPagingState{native: fmt.Sprintf("n%d", index)})
	}
	cache.put("k00", remoteItemPagingState{native: "touched"})
	cache.put("overflow", remoteItemPagingState{native: "new"})

	if _, ok := cache.peek("k00"); !ok {
		t.Fatal("the most recently committed continuation was evicted")
	}
	if _, ok := cache.peek("k01"); ok {
		t.Fatal("the least recently committed continuation survived eviction")
	}
	if _, ok := cache.peek("overflow"); !ok {
		t.Fatal("the newly inserted continuation was evicted")
	}
}

// A forward page that shares no position with the retained window and cannot
// prove it abuts its newest item is not a rewrite: the source keeps the
// incarnation, so a cursor minted before the append stays live, and it records
// the span the page may have skipped instead of rotating. What must never happen
// is a local answer that spans the unobserved middle: once the remote cursor is
// exhausted, a complete window serves only the contiguous prefix below the
// oldest recorded span, a boundary above it fails closed as stale, and a boundary
// below it is still answered locally.
//
// This replaces the round-eight answer, TestRemoteHubSourceRejectsGappedForwardAppend,
// which rotated the incarnation and failed the pre-append boundary stale. That
// rule assumed the observed page could only be contiguous if it resumed at
// Entry+1 of the retained newest, but entry ordinals skip for logical groups with
// no visible items (TestEmptyLogicalGroupReservesOrdinalInFullAndIndexedProjections),
// so it staled live cursors on ordinary appends.
func TestRemoteHubSourceRecordsUnobservedForwardSpanWithoutRotating(t *testing.T) {
	source, calls := newScriptedRemote(t, "host", func(_ string, params json.RawMessage) scriptedReply {
		var remote appwire.ThreadTurnsListParams
		if err := json.Unmarshal(params, &remote); err != nil {
			t.Errorf("decode turns params: %v", err)
		}
		if remote.Before != nil {
			return remoteWithoutBefore()
		}
		if remote.Cursor == "" {
			return scriptedReply{result: itemPageWithKeyedEntries("", 1, 2, 3, 4, 5, 6, 7, 8, 9, 10)}
		}
		return scriptedReply{result: itemPageWithKeyedEntries("", 1, 2, 3, 4)}
	})

	first, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{Ref: "host:t1", ItemsView: "fragment"})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if !first.Exhausted {
		t.Fatalf("first page = %+v, want a complete page", first)
	}
	// The hub's size packer can mint a continuation at an interior boundary of a
	// complete page.
	replay, err := appitempaging.EncodeCursor(first.Identity, first.Candidates.Candidates[4].Position)
	if err != nil {
		t.Fatalf("encode replay cursor: %v", err)
	}

	// The transcript grows past the retained window: a fresh read returns a much
	// newer tail that shares no position with the retained window and does not
	// resume at the successor of its newest item (entry 40 does not succeed entry
	// 10, and an empty logical group between them cannot be ruled out either).
	grown, err := source.ItemCandidatesFromRead(context.Background(), appwire.ThreadReadParams{Ref: "host:t1"}, appwire.ThreadReadResponse{
		Thread:      appwire.Thread{Turns: itemPageWithKeyedEntries("", 40, 41, 42, 43, 44, 45, 46, 47, 48, 49).Data},
		OlderCursor: remoteItemCursor(t, 40),
	})
	if err != nil {
		t.Fatalf("grown read: %v", err)
	}
	if grown.Identity != first.Identity {
		t.Fatalf("disjoint append rotated the identity: got %+v, want the retained %+v", grown.Identity, first.Identity)
	}
	if _, err := appitempaging.DecodeCursor(replay, grown.Identity); err != nil {
		t.Fatalf("a cursor minted before the append no longer decodes: %v", err)
	}

	// The pre-append boundary stays live and is answered through the remote cursor,
	// whose authority covers the span the retained window never observed.
	served, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Cursor: replay,
	})
	if err != nil {
		t.Fatalf("replayed boundary: %v", err)
	}
	if got := served.Candidates.Candidates; len(got) != 4 || got[0].Position.Entry != 1 {
		t.Fatalf("replayed candidates = %+v, want the remote's page [1,2,3,4]", got)
	}
	if !served.Exhausted {
		t.Fatalf("replayed page = %+v, want exhaustion", served)
	}
	var forwarded appwire.ThreadTurnsListParams
	if err := json.Unmarshal(lastMethodCall(t, calls(), appwire.MethodThreadTurnsList), &forwarded); err != nil {
		t.Fatalf("decode replayed params: %v", err)
	}
	if forwarded.Cursor == "" {
		t.Fatal("the replayed boundary was answered locally from a gapped window instead of through the remote cursor")
	}

	// The remote cursor is exhausted now and the window still holds no proof of
	// the middle, so a boundary above the unobserved span must fail closed rather
	// than be served from a window that silently omits it.
	aboveSpan, err := appitempaging.EncodeCursor(first.Identity, appwire.ThreadItemPosition{Entry: 45})
	if err != nil {
		t.Fatalf("encode boundary above the span: %v", err)
	}
	if _, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Cursor: aboveSpan,
	}); err == nil {
		t.Fatal("a boundary above the unobserved span was served from the gapped window")
	} else {
		requireInverseStale(t, err)
	}

	// A boundary below the span is still served locally from the contiguous
	// prefix, so the retained window keeps answering every boundary it can prove.
	belowSpan, err := appitempaging.EncodeCursor(first.Identity, appwire.ThreadItemPosition{Entry: 8})
	if err != nil {
		t.Fatalf("encode boundary below the span: %v", err)
	}
	below, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Cursor: belowSpan,
	})
	if err != nil {
		t.Fatalf("boundary below the unobserved span: %v", err)
	}
	if got := below.Candidates.Candidates; len(got) != 7 || got[0].Position.Entry != 1 || got[len(got)-1].Position.Entry != 7 {
		t.Fatalf("boundary below the span = %+v, want the contiguous prefix [1..7]", got)
	}
	if !below.Exhausted {
		t.Fatalf("boundary below the span = %+v, want exhaustion", below)
	}
}

// Round ten: a forward append leaves an unobserved span between the retained
// window and the new tail ([1..5] and then [40..49] leave 6..39 unobserved), and
// the client then fills that span piecewise through the retained remote cursor.
// No single page spans both edges, so bookkeeping that clears a span only when
// one page reaches from one edge to the other keeps it forever: once the remote
// cursor is exhausted the complete window serves only the prefix below the span,
// and replaying a cursor minted for the tail page fails as stale even though its
// boundary is retained and the transcript is fully observed. That defeats the
// idempotent-replay invariant the retained window exists for.
func TestRemoteHubSourceKeepsTailCursorsLiveAfterPiecewiseSpanFill(t *testing.T) {
	cursor40 := remoteItemCursor(t, 40)
	cursor30 := remoteItemCursor(t, 30)
	source, _ := newScriptedRemote(t, "host", func(_ string, params json.RawMessage) scriptedReply {
		var remote appwire.ThreadTurnsListParams
		if err := json.Unmarshal(params, &remote); err != nil {
			t.Errorf("decode turns params: %v", err)
			return scriptedReply{result: appwire.ThreadTurnsListResponse{}}
		}
		if remote.Before != nil {
			return remoteWithoutBefore()
		}
		switch remote.Cursor {
		case "":
			return scriptedReply{result: itemPageWithKeyedEntries("", remoteEntries(1, 5)...)}
		case cursor40:
			return scriptedReply{result: itemPageWithKeyedEntries(cursor30, remoteEntries(30, 39)...)}
		case cursor30:
			return scriptedReply{result: itemPageWithKeyedEntries("", remoteEntries(6, 29)...)}
		default:
			t.Errorf("unexpected remote cursor %q", remote.Cursor)
			return scriptedReply{result: appwire.ThreadTurnsListResponse{}}
		}
	})

	retained, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{Ref: "host:t1", ItemsView: "fragment"})
	if err != nil {
		t.Fatalf("retained window: %v", err)
	}
	if !retained.Exhausted || retained.Candidates.OlderCursor != "" {
		t.Fatalf("retained window = %+v, want a complete page with no cursor", retained)
	}

	// The transcript grows: a fresh read returns the forward tail [40..49], which
	// shares no position with the retained window and does not resume at its
	// successor, so the span between them is recorded rather than assumed.
	grown, err := source.ItemCandidatesFromRead(context.Background(), appwire.ThreadReadParams{Ref: "host:t1"}, appwire.ThreadReadResponse{
		Thread:      appwire.Thread{Turns: itemPageWithKeyedEntries("", remoteEntries(40, 49)...).Data},
		OlderCursor: cursor40,
	})
	if err != nil {
		t.Fatalf("appended tail read: %v", err)
	}
	if grown.Identity != retained.Identity {
		t.Fatalf("appended tail rotated the identity: got %+v, want %+v", grown.Identity, retained.Identity)
	}
	tailCursor := grown.Candidates.OlderCursor
	if grown.Exhausted || tailCursor == "" {
		t.Fatalf("appended tail = %+v, want a live continuation over the unobserved span", grown)
	}

	// The client pages back through the remote cursor. Each page is fetched as the
	// continuation of the previous one, so together they observe every position
	// between the retained window and the tail.
	cursor := tailCursor
	for step, want := range []struct{ oldest, newest uint64 }{{30, 39}, {6, 29}} {
		filled, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
			Ref: "host:t1", ItemsView: "fragment", Cursor: cursor,
		})
		if err != nil {
			t.Fatalf("span fill step %d: %v", step, err)
		}
		got := filled.Candidates.Candidates
		if len(got) == 0 || got[0].Position.Entry != want.oldest || got[len(got)-1].Position.Entry != want.newest {
			t.Fatalf("span fill step %d = %+v, want entries [%d..%d]", step, got, want.oldest, want.newest)
		}
		cursor = filled.Candidates.OlderCursor
	}
	if cursor != "" {
		t.Fatalf("span fill left cursor %q, want the remote cursor exhausted", cursor)
	}

	// The whole window is observed now, so the cursor minted for the tail page must
	// still be answered: its boundary is retained and nothing between it and the
	// retained window was skipped.
	replayed, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Cursor: tailCursor,
	})
	if err != nil {
		t.Fatalf("replayed tail cursor: %v", err)
	}
	got := replayed.Candidates.Candidates
	if len(got) != 39 || got[0].Position.Entry != 1 || got[len(got)-1].Position.Entry != 39 {
		t.Fatalf("replayed tail cursor = %+v, want the filled prefix [1..39]", got)
	}
	if !replayed.Exhausted || replayed.Candidates.OlderCursor != "" {
		t.Fatalf("replayed tail cursor = %+v, want exhaustion", replayed)
	}
}

// An ordinary append can advance the visible entry ordinal by more than one:
// every logical group consumes an entry ordinal, including one that projects no
// visible item, so the next visible turn after entry 10 can be entry 12. A fresh
// page that resumes at that later entry is not a rewrite; rotating the
// incarnation over it would stale the cursor a client minted before the append.
func TestRemoteHubSourceKeepsIdentityAcrossSkippedEntryAppend(t *testing.T) {
	// The remote cursor the first page carries names that page's oldest item (8),
	// and the client's replay names the newest retained item (10): the source
	// rebases the retained cursor onto the caller's boundary before forwarding it.
	older := remoteItemCursor(t, 8)
	rebased := remoteItemCursor(t, 10)
	source, calls := newScriptedRemote(t, "host", func(_ string, params json.RawMessage) scriptedReply {
		var remote appwire.ThreadTurnsListParams
		if err := json.Unmarshal(params, &remote); err != nil {
			t.Errorf("decode turns params: %v", err)
		}
		switch remote.Cursor {
		case "":
			return scriptedReply{result: itemPageWithKeyedEntries(older, 8, 10)}
		case rebased:
			return scriptedReply{result: itemPageWithKeyedEntries("", 4, 5, 6)}
		default:
			t.Errorf("unexpected remote cursor %q", remote.Cursor)
			return scriptedReply{result: appwire.ThreadTurnsListResponse{}}
		}
	})

	first, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{Ref: "host:t1", ItemsView: "fragment"})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if first.Candidates.OlderCursor == "" {
		t.Fatalf("first page = %+v, want a live cursor", first)
	}

	// Ordinal 11 is a logical group with no visible items, so the appended tail
	// resumes at entry 12.
	appended, err := source.ItemCandidatesFromRead(context.Background(), appwire.ThreadReadParams{Ref: "host:t1"}, appwire.ThreadReadResponse{
		Thread:      appwire.Thread{Turns: itemPageWithKeyedEntries("", 12, 13).Data},
		OlderCursor: remoteItemCursor(t, 12),
	})
	if err != nil {
		t.Fatalf("appended read: %v", err)
	}
	if appended.Identity != first.Identity {
		t.Fatalf("skipped-entry append rotated the identity: got %+v, want the retained %+v", appended.Identity, first.Identity)
	}
	if _, err := appitempaging.DecodeCursor(first.Candidates.OlderCursor, appended.Identity); err != nil {
		t.Fatalf("a cursor minted before the append no longer decodes: %v", err)
	}

	// The cursor stays live, and its continuation is answered from the remote: the
	// retained window never observed the span between the two pages, so the remote
	// cursor is the authority for what lies between them.
	replay, err := appitempaging.EncodeCursor(first.Identity, first.Candidates.Candidates[1].Position)
	if err != nil {
		t.Fatalf("encode replayed boundary: %v", err)
	}
	continuation, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Cursor: replay,
	})
	if err != nil {
		t.Fatalf("continuation of a pre-append cursor: %v", err)
	}
	if got := continuation.Candidates.Candidates; len(got) != 3 || got[0].Position.Entry != 4 {
		t.Fatalf("continuation = %+v, want the remote's older page [4,5,6]", got)
	}
	if !continuation.Exhausted {
		t.Fatalf("continuation = %+v, want exhaustion", continuation)
	}
	var advanced appwire.ThreadTurnsListParams
	if err := json.Unmarshal(lastMethodCall(t, calls(), appwire.MethodThreadTurnsList), &advanced); err != nil {
		t.Fatalf("decode continuation params: %v", err)
	}
	if advanced.Cursor != rebased {
		t.Fatalf("continuation remote cursor = %q, want the boundary rebased to %q", advanced.Cursor, rebased)
	}
}

// A decoded cursor boundary is a fence, not free-form input: it must still name
// an item the retained window observed before it is rebased and forwarded. A
// caller that preserves a valid identity but moves the boundary would otherwise
// page the remote from a position this incarnation never proved.
func TestRemoteHubSourceRejectsCursorBoundaryOutsideRetainedWindow(t *testing.T) {
	source, calls := newScriptedRemote(t, "host", func(_ string, params json.RawMessage) scriptedReply {
		var remote appwire.ThreadTurnsListParams
		if err := json.Unmarshal(params, &remote); err != nil {
			t.Errorf("decode turns params: %v", err)
		}
		if remote.Cursor != "" {
			t.Errorf("tampered boundary reached the remote: %q", remote.Cursor)
		}
		return scriptedReply{result: itemPageWithKeyedEntries(remoteItemCursor(t, 10), 10)}
	})

	first, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{Ref: "host:t1", ItemsView: "fragment"})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if first.Candidates.OlderCursor == "" {
		t.Fatalf("first page = %+v, want a live cursor", first)
	}
	tampered, err := appitempaging.EncodeCursor(first.Identity, appwire.ThreadItemPosition{Entry: 9999})
	if err != nil {
		t.Fatalf("encode tampered cursor: %v", err)
	}

	if _, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Cursor: tampered,
	}); err == nil {
		t.Fatal("a cursor boundary outside the retained window was rebased and forwarded")
	} else {
		requireInverseStale(t, err)
	}
	for _, call := range calls() {
		if call.method != appwire.MethodThreadTurnsList {
			continue
		}
		var remote appwire.ThreadTurnsListParams
		if err := json.Unmarshal(call.params, &remote); err != nil {
			t.Fatalf("decode turns params: %v", err)
		}
		if remote.Cursor != "" {
			t.Fatalf("the tampered boundary reached the remote: %q", remote.Cursor)
		}
	}
}

// The remote hub is a separate process, possibly a different version: like the
// local daemon source, this source validates a continuation page before it is
// retained. A page that does not progress strictly past the boundary the remote
// was asked to continue from, or a cursor that does not canonically name the page
// it arrived with under the identity the request cursor carried, is a stale or
// repeating remote answer: retaining it would hand the same page back forever and
// leave every controller cursor minted from it non-advancing.
func TestRemoteHubSourceRejectsInvalidRemoteContinuationPages(t *testing.T) {
	boundary := remoteItemCursor(t, 40)
	cases := []struct {
		name string
		page appwire.ThreadTurnsListResponse
	}{
		{
			name: "repeated page does not progress",
			page: itemPageWithKeyedEntries(boundary, remoteEntries(40, 49)...),
		},
		{
			name: "cursor does not name the page it arrived with",
			page: itemPageWithKeyedEntries(boundary, remoteEntries(30, 39)...),
		},
		{
			name: "cursor comes from another incarnation",
			page: itemPageWithKeyedEntries(remoteItemCursorFor(t, "remote-incarnation-2", 30), remoteEntries(30, 39)...),
		},
		{
			name: "cursor without a page",
			page: appwire.ThreadTurnsListResponse{NextCursor: remoteItemCursor(t, 30)},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			source, _ := newScriptedRemote(t, "host", func(_ string, params json.RawMessage) scriptedReply {
				var remote appwire.ThreadTurnsListParams
				if err := json.Unmarshal(params, &remote); err != nil {
					t.Errorf("decode turns params: %v", err)
				}
				if remote.Cursor == "" {
					return scriptedReply{result: itemPageWithKeyedEntries(boundary, remoteEntries(40, 49)...)}
				}
				return scriptedReply{result: tc.page}
			})

			first, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{Ref: "host:t1", ItemsView: "fragment"})
			if err != nil {
				t.Fatalf("first page: %v", err)
			}
			if first.Exhausted || first.Candidates.OlderCursor == "" {
				t.Fatalf("first page = %+v, want a live cursor", first)
			}

			if _, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
				Ref: "host:t1", ItemsView: "fragment", Cursor: first.Candidates.OlderCursor,
			}); err == nil {
				t.Fatal("an invalid remote continuation page was retained")
			} else {
				requireInverseStale(t, err)
			}

			// Nothing was cached: the retained cursor and window still name exactly
			// the first page, so a correct remote answer can still continue it.
			state, ok := source.itemPaging.peek(remoteItemPagingKey("host", "t1"))
			if !ok || state.native != boundary || len(state.candidates) != 10 {
				t.Fatalf("retained state after the rejection = %+v, want the first page under %q", state, boundary)
			}
		})
	}
}

// The mirrored rule tolerates what the local daemon source tolerates: a remote
// page that rescans the requested boundary is clipped to the items strictly older
// than it, rather than failing the continuation or re-serving items the caller
// already holds.
func TestRemoteHubSourceClipsRemoteContinuationPageToTheRequestedBoundary(t *testing.T) {
	boundary := remoteItemCursor(t, 40)
	source, _ := newScriptedRemote(t, "host", func(_ string, params json.RawMessage) scriptedReply {
		var remote appwire.ThreadTurnsListParams
		if err := json.Unmarshal(params, &remote); err != nil {
			t.Errorf("decode turns params: %v", err)
			return scriptedReply{result: appwire.ThreadTurnsListResponse{}}
		}
		if remote.Cursor == "" {
			return scriptedReply{result: itemPageWithKeyedEntries(boundary, remoteEntries(40, 49)...)}
		}
		// The remote answers the boundary at 40 with a page that reaches back above
		// it, the way a remote whose page limit is larger than the caller's request
		// would.
		return scriptedReply{result: itemPageWithKeyedEntries(remoteItemCursor(t, 38), remoteEntries(38, 45)...)}
	})

	first, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{Ref: "host:t1", ItemsView: "fragment"})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if first.Candidates.OlderCursor == "" {
		t.Fatalf("first page = %+v, want a live cursor", first)
	}

	clipped, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Cursor: first.Candidates.OlderCursor,
	})
	if err != nil {
		t.Fatalf("clipped continuation: %v", err)
	}
	got := clipped.Candidates.Candidates
	if len(got) != 2 || got[0].Position.Entry != 38 || got[1].Position.Entry != 39 {
		t.Fatalf("clipped continuation = %+v, want only the items below the requested boundary [38,39]", got)
	}
	if clipped.Exhausted || clipped.Candidates.OlderCursor == "" {
		t.Fatalf("clipped continuation = %+v, want a live cursor at the clipped page's oldest item", clipped)
	}
}

// Traversing a long transcript merges one page per continuation into the
// retained window. The bound must cap that window: past it the source rotates
// the incarnation and keeps only the newest page, so the cursor just returned
// stays live while older boundaries fail closed as stale instead of being
// answered from a silently truncated history.
func TestRemoteItemPagingBoundsRetainedCandidates(t *testing.T) {
	const pageSize = 40
	pages := remoteItemPagingCandidateCapacity/pageSize + 4
	var served atomic.Int64
	source, _ := newScriptedRemote(t, "host", func(_ string, _ json.RawMessage) scriptedReply {
		page := int(served.Add(1))
		base := uint64(2_000_000 - page*100)
		entries := make([]uint64, pageSize)
		for index := range entries {
			entries[index] = base - pageSize + 1 + uint64(index)
		}
		// The hub mints NextCursor at the packed page's oldest item; a cursor naming
		// any other position is refused before it is retained.
		cursor, err := appitempaging.EncodeCursor(remoteCursorIdentity(), appwire.ThreadItemPosition{Entry: entries[0]})
		if err != nil {
			t.Errorf("encode remote page cursor: %v", err)
			return scriptedReply{result: appwire.ThreadTurnsListResponse{}}
		}
		return scriptedReply{result: itemPageWithKeyedEntries(cursor, entries...)}
	})

	cursor := ""
	firstCursor := ""
	for page := range pages {
		result, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
			Ref: "host:t1", ItemsView: "fragment", Cursor: cursor,
		})
		if err != nil {
			t.Fatalf("page %d: %v", page, err)
		}
		if result.Candidates.OlderCursor == "" {
			t.Fatalf("page %d = %+v, want a live cursor", page, result)
		}
		if page == 0 {
			firstCursor = result.Candidates.OlderCursor
		}
		cursor = result.Candidates.OlderCursor
	}
	if _, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Cursor: firstCursor,
	}); err == nil {
		t.Fatal("a cursor older than the bounded retained window was still served")
	} else {
		requireInverseStale(t, err)
	}
}

// itemPageWithItemPositions builds one item-mode turn fragment carrying the
// given explicit (entry, item) positions, so a page can begin mid-entry.
func itemPageWithItemPositions(cursor string, positions ...appwire.ThreadItemPosition) appwire.ThreadTurnsListResponse {
	items := make([]appwire.ThreadItem, 0, len(positions))
	for _, position := range positions {
		pos := position
		items = append(items, appwire.ThreadItem{
			Type:          "text",
			ID:            fmt.Sprintf("item-%d-%d", position.Entry, position.Item),
			TranscriptKey: fmt.Sprintf("key-%d-%d", position.Entry, position.Item),
			Position:      &pos,
		})
	}
	return appwire.ThreadTurnsListResponse{
		Data:       []appwire.Turn{{ID: "turn-1", Items: items}},
		NextCursor: cursor,
	}
}

// A single entry can project several items, so a forward page whose first item
// is at a non-zero item index of the next entry leaves the earlier items of that
// entry (and any later items of the previous entry) unobserved. It is therefore
// not contiguous with the retained newest item and must rotate the incarnation
// instead of being unioned into a holed window. Regression guard for
// remotePositionsAdjacent treating any (entry+1) as the successor.
func TestRemoteHubSourceRejectsForwardPageBeginningMidEntry(t *testing.T) {
	source, _ := newScriptedRemote(t, "host", func(_ string, _ json.RawMessage) scriptedReply {
		return scriptedReply{result: itemPageWithItemPositions(remoteItemCursor(t, 10), appwire.ThreadItemPosition{Entry: 10})}
	})

	first, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{Ref: "host:t1", ItemsView: "fragment"})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if first.Candidates.OlderCursor == "" {
		t.Fatalf("first page = %+v, want a live cursor", first)
	}

	// Entry 11 is observed from item 5 onward: items 0..4 of entry 11 were never
	// returned, so the page does not abut the retained newest item (10, 0).
	grown, err := source.ItemCandidatesFromRead(context.Background(), appwire.ThreadReadParams{Ref: "host:t1"}, appwire.ThreadReadResponse{
		Thread: appwire.Thread{Turns: itemPageWithItemPositions("", appwire.ThreadItemPosition{Entry: 11, Item: 5}, appwire.ThreadItemPosition{Entry: 11, Item: 6}).Data},
		// Canonical for that window: its oldest item is (11, 5), not (11, 0).
		OlderCursor: remoteItemCursorAt(t, appwire.ThreadItemPosition{Entry: 11, Item: 5}),
	})
	if err != nil {
		t.Fatalf("grown read: %v", err)
	}
	if grown.Identity == first.Identity {
		t.Fatalf("non-abutting forward page kept identity %+v, want a fresh incarnation", grown.Identity)
	}
}

// itemPageEndingMidTurn builds one item-mode page whose single turn fragment
// carries HasLaterItems, i.e. the remote returned only the leading items of a
// turn that continues after the page.
func itemPageEndingMidTurn(cursor string, positions ...appwire.ThreadItemPosition) appwire.ThreadTurnsListResponse {
	page := itemPageWithItemPositions(cursor, positions...)
	page.Data[0].HasLaterItems = true
	return page
}

// A page that ends mid-turn leaves later items of that turn unobserved. A fresh
// page that resumes at the next entry is position-adjacent, but the retained
// fragment's HasLaterItems records that items in between exist: unioning the two
// would retain a holed window whose later completion silently omits those items.
// The incarnation must rotate instead, so the pre-append boundary fails closed.
func TestRemoteHubSourceRejectsForwardMergeAcrossMidTurnBoundary(t *testing.T) {
	source, _ := newScriptedRemote(t, "host", func(_ string, _ json.RawMessage) scriptedReply {
		return scriptedReply{result: itemPageEndingMidTurn(remoteItemCursor(t, 5),
			appwire.ThreadItemPosition{Entry: 5, Item: 0},
			appwire.ThreadItemPosition{Entry: 5, Item: 1},
		)}
	})

	first, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{Ref: "host:t1", ItemsView: "fragment"})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if first.Candidates.OlderCursor == "" {
		t.Fatalf("first page = %+v, want a live cursor", first)
	}

	// The transcript grew: the fresh tail starts at the next entry (position
	// (6,0)), position-adjacent to the retained newest (5,1) but skipping the
	// remainder of entry 5 that the retained fragment's flag says exists.
	grown, err := source.ItemCandidatesFromRead(context.Background(), appwire.ThreadReadParams{Ref: "host:t1"}, appwire.ThreadReadResponse{
		Thread:      appwire.Thread{Turns: itemPageWithItemPositions("", appwire.ThreadItemPosition{Entry: 6, Item: 0}).Data},
		OlderCursor: remoteItemCursor(t, 6),
	})
	if err != nil {
		t.Fatalf("grown read: %v", err)
	}
	if grown.Identity == first.Identity {
		t.Fatalf("a mid-turn boundary was merged as contiguous: identity %+v reused", grown.Identity)
	}
	if _, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Cursor: first.Candidates.OlderCursor,
	}); err == nil {
		t.Fatal("a cursor minted before the rotation was still served")
	} else {
		requireInverseStale(t, err)
	}
}

// A remote page that alone exceeds the retained window bound must not be kept
// wholesale: the rotated window keeps only the newest candidates that fit, so
// the documented bound holds even for one oversized page.
func TestRemoteItemPagingTrimsOversizedRotatedPage(t *testing.T) {
	oversized := remoteItemPagingCandidateCapacity + 25
	entries := make([]uint64, oversized)
	for index := range entries {
		entries[index] = uint64(index + 1)
	}
	source, _ := newScriptedRemote(t, "host", func(_ string, _ json.RawMessage) scriptedReply {
		// Canonical for the page below: the cursor names its oldest item, entry 1.
		return scriptedReply{result: itemPageWithKeyedEntries(remoteItemCursor(t, 1), entries...)}
	})

	first, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{Ref: "host:t1", ItemsView: "fragment"})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	state, ok := source.itemPaging.peek(remoteItemPagingKey("host", "t1"))
	if !ok {
		t.Fatal("no retained paging state")
	}
	if len(state.candidates) != remoteItemPagingCandidateCapacity {
		t.Fatalf("retained candidates = %d, want the bound %d", len(state.candidates), remoteItemPagingCandidateCapacity)
	}
	if got := state.candidates[len(state.candidates)-1].Position.Entry; got != uint64(oversized) {
		t.Fatalf("retained newest entry = %d, want %d (the newest page item)", got, oversized)
	}
	if remoteItemCandidatesBytes(state.candidates) > remoteItemPagingByteCapacity {
		t.Fatalf("retained window bytes = %d, want <= %d", remoteItemCandidatesBytes(state.candidates), remoteItemPagingByteCapacity)
	}
	// The rotation trimmed the page, so the continuation it minted must name a
	// position the retained window actually holds; otherwise the caller's first
	// continuation fails ValidateCursorBoundary as stale.
	if first.Candidates.OlderCursor == "" {
		t.Fatalf("first page = %+v, want a live continuation cursor", first)
	}
	before, err := appitempaging.DecodeCursor(first.Candidates.OlderCursor, first.Identity)
	if err != nil {
		t.Fatalf("decode first cursor: %v", err)
	}
	if len(first.Candidates.Candidates) == 0 || before != first.Candidates.Candidates[0].Position {
		t.Fatalf("cursor boundary = %+v, want the returned window's oldest %+v", before, first.Candidates.Candidates)
	}
	continuation, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Cursor: first.Candidates.OlderCursor,
	})
	if err != nil {
		t.Fatalf("continuation after trimming the rotated page = %v, want it to resume from a retained boundary", err)
	}
	if continuation.Candidates.OlderCursor == "" {
		t.Fatalf("continuation = %+v, want a live cursor", continuation)
	}
}

// The byte bound is enforced on a single page too: the newest candidates that
// fit the budget are retained, and the newest candidate is kept even when it
// alone exceeds the budget so the window is never emptied.
func TestRemoteItemPagingTrimsOversizedRotatedPageByBytes(t *testing.T) {
	const itemBytes = 2 << 20
	page := itemPageWithLargeText(remoteItemCursor(t, 1), 5, itemBytes)
	source, _ := newScriptedRemote(t, "host", func(_ string, _ json.RawMessage) scriptedReply {
		return scriptedReply{result: page}
	})

	first, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{Ref: "host:t1", ItemsView: "fragment"})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	state, ok := source.itemPaging.peek(remoteItemPagingKey("host", "t1"))
	if !ok {
		t.Fatal("no retained paging state")
	}
	// The retained run is the newest one that fits the budget. The exact count is
	// not pinned to a literal here: completing the estimate (round eleven) made each
	// candidate's measured size include its turn-level fields, so the boundary moved
	// by a few dozen bytes; the property is that the window is maximal — no dropped
	// candidate would still have fit.
	pageCandidates, err := appitempaging.CandidatesFromTurns(page.Data)
	if err != nil {
		t.Fatalf("page candidates: %v", err)
	}
	requireNewestRetainedRunThatFits(t, pageCandidates, state.candidates)
	if got := state.candidates[len(state.candidates)-1].Position.Entry; got != 5 {
		t.Fatalf("retained newest entry = %d, want 5", got)
	}
	// As above: the trimmed rotation must mint its continuation from the retained
	// suffix, or the first continuation is served a never-retained boundary.
	if first.Candidates.OlderCursor == "" {
		t.Fatalf("first page = %+v, want a live continuation cursor", first)
	}
	before, err := appitempaging.DecodeCursor(first.Candidates.OlderCursor, first.Identity)
	if err != nil {
		t.Fatalf("decode first cursor: %v", err)
	}
	if len(first.Candidates.Candidates) == 0 || before != first.Candidates.Candidates[0].Position {
		t.Fatalf("cursor boundary = %+v, want the returned window's oldest %+v", before, first.Candidates.Candidates)
	}
	if _, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Cursor: first.Candidates.OlderCursor,
	}); err != nil {
		t.Fatalf("continuation after trimming the rotated page = %v, want it to resume from a retained boundary", err)
	}
}

// requireNewestRetainedRunThatFits asserts a byte-trimmed window is the newest run
// that fits the budget: the window is inside the bound, and the next older candidate
// of the page would push it past the bound, so neither a longer nor a shorter suffix
// would be right.
func requireNewestRetainedRunThatFits(t *testing.T, page, retained []appitempaging.TranscriptItemCandidate) {
	t.Helper()
	kept := remoteItemCandidatesBytes(retained)
	if kept > remoteItemPagingByteCapacity {
		t.Fatalf("retained window bytes = %d, want <= %d", kept, remoteItemPagingByteCapacity)
	}
	if len(retained) == 0 {
		t.Fatal("no candidates retained")
	}
	if len(retained) >= len(page) {
		t.Fatalf("retained candidates = %d, want the byte bound to drop the oldest of %d", len(retained), len(page))
	}
	older := page[len(page)-len(retained)-1]
	if kept+remoteItemCandidateBytes(older) <= remoteItemPagingByteCapacity {
		t.Fatalf("retained window bytes = %d plus the next older candidate's %d still fit %d: position %+v was dropped early",
			kept, remoteItemCandidateBytes(older), remoteItemPagingByteCapacity, older.Position)
	}
}

// itemPageWithLargeText builds one item-mode page of count items whose payload
// is size bytes each, so a single page can exceed the byte bound.
func itemPageWithLargeText(cursor string, count, size int) appwire.ThreadTurnsListResponse {
	items := make([]appwire.ThreadItem, 0, count)
	for index := range count {
		items = append(items, appwire.ThreadItem{
			Type:          "text",
			ID:            fmt.Sprintf("item-%d", index),
			TranscriptKey: fmt.Sprintf("key-%d", index),
			Position:      &appwire.ThreadItemPosition{Entry: uint64(index + 1)},
			Text:          strings.Repeat("x", size),
		})
	}
	return appwire.ThreadTurnsListResponse{
		Data:       []appwire.Turn{{ID: "turn-1", Items: items}},
		NextCursor: cursor,
	}
}

// The retained byte bound must account for the nested image payloads of an item,
// not just its string fields: a page of base64 input images whose visible text is
// short would otherwise be retained far past the documented 8 MiB.
func TestRemoteItemPagingBoundsRetainedImageBytes(t *testing.T) {
	// Three 3 MiB images cannot fit two-to-a-page inside the 8 MiB bound, so the
	// newest two are retained and the third is dropped.
	const imageBytes = 3 << 20
	page := itemPageWithImages(remoteItemCursor(t, 1), 5, imageBytes)
	source, _ := newScriptedRemote(t, "host", func(_ string, _ json.RawMessage) scriptedReply {
		return scriptedReply{result: page}
	})

	first, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{Ref: "host:t1", ItemsView: "fragment"})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if first.Candidates.OlderCursor == "" {
		t.Fatalf("first page = %+v, want a live continuation cursor", first)
	}
	state, ok := source.itemPaging.peek(remoteItemPagingKey("host", "t1"))
	if !ok {
		t.Fatal("no retained paging state")
	}
	if got := remoteItemCandidatesBytes(state.candidates); got > remoteItemPagingByteCapacity {
		t.Fatalf("retained window bytes = %d, want <= %d", got, remoteItemPagingByteCapacity)
	}
	if len(state.candidates) != 2 {
		t.Fatalf("retained candidates = %d, want the newest 2 that fit the byte budget", len(state.candidates))
	}
	if got := state.candidates[len(state.candidates)-1].Position.Entry; got != 5 {
		t.Fatalf("retained newest entry = %d, want 5", got)
	}
	// As with the text-heavy page, the trimmed rotation must mint its continuation
	// from the retained suffix.
	before, err := appitempaging.DecodeCursor(first.Candidates.OlderCursor, first.Identity)
	if err != nil {
		t.Fatalf("decode first cursor: %v", err)
	}
	if len(first.Candidates.Candidates) == 0 || before != first.Candidates.Candidates[0].Position {
		t.Fatalf("cursor boundary = %+v, want the returned window's oldest %+v", before, first.Candidates.Candidates)
	}
}

// itemPageWithImages builds one item-mode page of count items whose payload is an
// input image of size bytes each, so the page's retention cost lives in a field a
// string-only estimate cannot see.
func itemPageWithImages(cursor string, count, size int) appwire.ThreadTurnsListResponse {
	items := make([]appwire.ThreadItem, 0, count)
	for index := range count {
		items = append(items, appwire.ThreadItem{
			Type:          "text",
			ID:            fmt.Sprintf("item-%d", index),
			TranscriptKey: fmt.Sprintf("key-%d", index),
			Position:      &appwire.ThreadItemPosition{Entry: uint64(index + 1)},
			Images: []appwire.InputItem{{
				Type:      "image",
				MediaType: "image/png",
				Data:      make([]byte, size),
			}},
		})
	}
	return appwire.ThreadTurnsListResponse{
		Data:       []appwire.Turn{{ID: "turn-1", Items: items}},
		NextCursor: cursor,
	}
}

// The byte bound must count every variable-length field the window retains, not just
// the payload fields a hand-written sum happened to remember. This page is large only
// through the fields such a sum misses — ThreadItem.ID, ToolName, CallID, Source,
// SteeringKind and ClientMutationID, plus the turn's own Status — with every Text,
// Delta, Output and image field empty, so an estimate that lists payload fields sees
// almost nothing while the window retains megabytes per candidate. It must still be
// trimmed to the documented bound, and its continuation cursor must still name the
// oldest retained position so the next page can be served.
func TestRemoteItemPagingBoundsRetainedVariableLengthFields(t *testing.T) {
	page := itemPageWithVariableLengthFields(remoteItemCursor(t, 1), 7, 256<<10)
	source, _ := newScriptedRemote(t, "host", func(_ string, _ json.RawMessage) scriptedReply {
		return scriptedReply{result: page}
	})

	first, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{Ref: "host:t1", ItemsView: "fragment"})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	state, ok := source.itemPaging.peek(remoteItemPagingKey("host", "t1"))
	if !ok {
		t.Fatal("no retained paging state")
	}
	pageCandidates, err := appitempaging.CandidatesFromTurns(page.Data)
	if err != nil {
		t.Fatalf("page candidates: %v", err)
	}
	requireNewestRetainedRunThatFits(t, pageCandidates, state.candidates)
	if first.Candidates.OlderCursor == "" {
		t.Fatalf("first page = %+v, want a live continuation cursor", first)
	}
	before, err := appitempaging.DecodeCursor(first.Candidates.OlderCursor, first.Identity)
	if err != nil {
		t.Fatalf("decode first cursor: %v", err)
	}
	if len(first.Candidates.Candidates) == 0 || before != first.Candidates.Candidates[0].Position {
		t.Fatalf("cursor boundary = %+v, want the returned window's oldest %+v", before, first.Candidates.Candidates)
	}
}

// itemPageWithVariableLengthFields builds one item-mode page of count items whose
// retention cost lives only in fields a Text/Delta/Output-only estimate cannot see:
// the item's identity, tool metadata, provenance, and the turn's own fields.
func itemPageWithVariableLengthFields(cursor string, count, size int) appwire.ThreadTurnsListResponse {
	payload := strings.Repeat("x", size)
	items := make([]appwire.ThreadItem, 0, count)
	for index := range count {
		items = append(items, appwire.ThreadItem{
			Type:             "commandExecution",
			ID:               payload,
			TranscriptKey:    fmt.Sprintf("key-%d", index),
			Position:         &appwire.ThreadItemPosition{Entry: uint64(index + 1)},
			ToolName:         payload,
			CallID:           payload,
			Source:           payload,
			SteeringKind:     payload,
			ClientMutationID: payload,
			Status:           appwire.TurnStatusCompleted,
		})
	}
	return appwire.ThreadTurnsListResponse{
		Data: []appwire.Turn{{
			ID:     "turn-1",
			Status: payload,
			Cost:   strings.Repeat("c", 64<<10),
			Items:  items,
		}},
		NextCursor: cursor,
	}
}

// The estimate walks the retained value, so every variable-length field a candidate
// holds contributes its own bytes. This pins the fields an earlier hand-written sum
// missed — the item's identity, tool metadata and provenance, and the turn's own
// fields — one at a time, including a nested metadata value and the item's raw
// payload.
func TestRemoteItemCandidateBytesCountsVariableLengthFields(t *testing.T) {
	const payloadBytes = 1024
	payload := strings.Repeat("x", payloadBytes)
	cases := []struct {
		name string
		set  func(*appitempaging.TranscriptItemCandidate)
	}{
		{"ThreadItem.ID", func(candidate *appitempaging.TranscriptItemCandidate) { candidate.Item.ID = payload }},
		{"ThreadItem.ToolName", func(candidate *appitempaging.TranscriptItemCandidate) { candidate.Item.ToolName = payload }},
		{"ThreadItem.CallID", func(candidate *appitempaging.TranscriptItemCandidate) { candidate.Item.CallID = payload }},
		{"ThreadItem.Source", func(candidate *appitempaging.TranscriptItemCandidate) { candidate.Item.Source = payload }},
		{"ThreadItem.SteeringKind", func(candidate *appitempaging.TranscriptItemCandidate) { candidate.Item.SteeringKind = payload }},
		{"ThreadItem.ClientMutationID", func(candidate *appitempaging.TranscriptItemCandidate) {
			candidate.Item.ClientMutationID = payload
		}},
		{"ThreadItem.TranscriptKey", func(candidate *appitempaging.TranscriptItemCandidate) {
			candidate.Item.TranscriptKey = payload
		}},
		{"ThreadItem.Raw", func(candidate *appitempaging.TranscriptItemCandidate) {
			candidate.Item.Raw = json.RawMessage(payload)
		}},
		{"InputItem.Data", func(candidate *appitempaging.TranscriptItemCandidate) {
			candidate.Item.Images = []appwire.InputItem{{Data: []byte(payload)}}
		}},
		{"InputItem.Metadata", func(candidate *appitempaging.TranscriptItemCandidate) {
			candidate.Item.Images = []appwire.InputItem{{Metadata: map[string]string{"key": payload}}}
		}},
		{"OutputImage.SHA", func(candidate *appitempaging.TranscriptItemCandidate) {
			candidate.Item.OutputImages = []appwire.OutputImage{{SHA: payload}}
		}},
		{"TurnID", func(candidate *appitempaging.TranscriptItemCandidate) { candidate.TurnID = payload }},
		{"Turn.ID", func(candidate *appitempaging.TranscriptItemCandidate) { candidate.Turn.ID = payload }},
		{"Turn.Status", func(candidate *appitempaging.TranscriptItemCandidate) { candidate.Turn.Status = payload }},
		{"Turn.Cost", func(candidate *appitempaging.TranscriptItemCandidate) { candidate.Turn.Cost = payload }},
		{"Turn.Error.Message", func(candidate *appitempaging.TranscriptItemCandidate) {
			candidate.Turn.Error = &appwire.TurnError{Message: payload}
		}},
		{"Turn.Error.AdditionalDetails", func(candidate *appitempaging.TranscriptItemCandidate) {
			candidate.Turn.Error = &appwire.TurnError{AdditionalDetails: payload}
		}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			candidate := appitempaging.TranscriptItemCandidate{}
			testCase.set(&candidate)
			if got := remoteItemCandidateBytes(candidate); got < payloadBytes {
				t.Fatalf("%s estimate = %d, want at least the %d-byte payload it holds", testCase.name, got, payloadBytes)
			}
		})
	}
}

// A page's candidates share the turn's fragment item slice, and the payload those
// items hold is counted through each candidate's own Item. Counting the shared slice
// once per candidate would multiply a page's measured size by its item count and trim
// windows that fit the bound, so a window of large items must stay close to the sum
// of the items themselves.
func TestRemoteItemCandidateBytesCountsSharedTurnItemsOnce(t *testing.T) {
	item := appwire.ThreadItem{
		Type:          "text",
		ID:            "item-1",
		TranscriptKey: "key-1",
		Position:      &appwire.ThreadItemPosition{Entry: 1},
		Text:          strings.Repeat("x", 1<<20),
	}
	turn := appwire.Turn{ID: "turn-1", Items: []appwire.ThreadItem{item}}
	candidate := appitempaging.TranscriptItemCandidate{TurnID: turn.ID, Turn: turn, Item: item, Position: *item.Position}
	if got := remoteItemCandidateBytes(candidate); got < 1<<20 || got >= 2<<20 {
		t.Fatalf("candidate estimate = %d, want its own 1 MiB item payload counted once", got)
	}
	window := make([]appitempaging.TranscriptItemCandidate, 8)
	for index := range window {
		window[index] = candidate
	}
	if got := remoteItemCandidatesBytes(window); got > 9<<20 {
		t.Fatalf("window estimate = %d, want the eight candidates' own payload (~8 MiB), not the shared fragment slice once per candidate", got)
	}
}

// A remote hub is a separate process and may be a different version, so its item
// fragments must satisfy the contract the local daemon source validates before
// anything is merged or cached: strictly increasing, uniquely-keyed candidates.
// An out-of-order page must fail closed rather than poison the retained cursor
// identity for later continuations.
func TestRemoteHubSourceRejectsUnorderedRemoteItemPage(t *testing.T) {
	source, _ := newScriptedRemote(t, "host", func(_ string, _ json.RawMessage) scriptedReply {
		return scriptedReply{result: itemPageWithKeyedEntries(remoteItemCursor(t, 8), 10, 8)}
	})
	if _, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{Ref: "host:t1", ItemsView: "fragment"}); err == nil {
		t.Fatal("an out-of-order remote item page was accepted")
	} else if !strings.Contains(err.Error(), "strictly increasing") {
		t.Fatalf("error = %v, want a strict-order rejection", err)
	}
	if _, ok := source.itemPaging.peek(remoteItemPagingKey("host", "t1")); ok {
		t.Fatal("a rejected page was retained")
	}
}

// The already-materialized read path validates the same contract: a page whose
// fragments repeat a transcript key must fail closed before an identity is minted
// over a window the paging package can never regroup.
func TestRemoteHubSourceRejectsDuplicateKeyRemoteItemRead(t *testing.T) {
	source := NewRemoteHubSource("host", nil, nil)
	page := itemPageWithKeyedEntries("", 4, 5)
	page.Data[0].Items[1].TranscriptKey = page.Data[0].Items[0].TranscriptKey
	_, err := source.ItemCandidatesFromRead(context.Background(), appwire.ThreadReadParams{Ref: "host:t1"}, appwire.ThreadReadResponse{
		Thread:      appwire.Thread{Turns: page.Data},
		OlderCursor: remoteItemCursor(t, 4),
	})
	if err == nil {
		t.Fatal("a remote item read with a duplicated transcript key was accepted")
	} else if !strings.Contains(err.Error(), "repeats transcript key") {
		t.Fatalf("error = %v, want a duplicate-key rejection", err)
	}
	if _, ok := source.itemPaging.peek(remoteItemPagingKey("host", "t1")); ok {
		t.Fatal("a rejected read was retained")
	}
}

// Sparse within-entry item positions are valid: transcriptindex indexes each
// visible item by its content-part slot (apptranscript.ProjectEntryParts), so
// collapsed thinking runs, suppressed parts, and flushed items remapped to
// math.MaxUint32 leave legitimate gaps inside an entry. Fresh reads, item
// paging, and compatibility reads must all accept strictly increasing sparse
// positions, retain the window, and mint a decodable cursor at the oldest
// position.
func TestRemoteHubSourceAcceptsSparseRemoteItemPage(t *testing.T) {
	sparsePositions := []appwire.ThreadItemPosition{
		{Entry: 10, Item: 0},
		{Entry: 10, Item: 2},
		{Entry: 11, Item: 1},
		{Entry: 12, Item: 0},
		{Entry: 12, Item: math.MaxUint32},
	}
	remoteCursor := remoteItemCursorAt(t, sparsePositions[0])
	page := itemPageWithItemPositions(remoteCursor, sparsePositions...)

	assertPositions := func(t *testing.T, label string, candidates []appitempaging.TranscriptItemCandidate) {
		t.Helper()
		if len(candidates) != len(sparsePositions) {
			t.Fatalf("%s candidate count = %d, want %d", label, len(candidates), len(sparsePositions))
		}
		for i, want := range sparsePositions {
			if candidates[i].Position != want {
				t.Fatalf("%s candidate[%d].Position = %+v, want %+v", label, i, candidates[i].Position, want)
			}
		}
	}
	assertDecodesOldest := func(t *testing.T, label, cursor string, identity appitempaging.CursorIdentity) {
		t.Helper()
		if cursor == "" {
			t.Fatalf("%s returned empty OlderCursor", label)
		}
		got, err := appitempaging.DecodeCursor(cursor, identity)
		if err != nil {
			t.Fatalf("%s DecodeCursor: %v", label, err)
		}
		if got != sparsePositions[0] {
			t.Fatalf("%s cursor boundary = %+v, want oldest %+v", label, got, sparsePositions[0])
		}
	}

	t.Run("ListItemCandidates", func(t *testing.T) {
		source, _ := newScriptedRemote(t, "host", func(_ string, _ json.RawMessage) scriptedReply {
			return scriptedReply{result: page}
		})
		listed, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{Ref: "host:t1", ItemsView: "fragment"})
		if err != nil {
			t.Fatalf("ListItemCandidates: %v", err)
		}
		if listed.Exhausted {
			t.Fatal("ListItemCandidates reported Exhausted with a live remote cursor")
		}
		assertPositions(t, "ListItemCandidates", listed.Candidates.Candidates)
		assertDecodesOldest(t, "ListItemCandidates", listed.Candidates.OlderCursor, listed.Identity)
		if retained, ok := source.itemPaging.peek(remoteItemPagingKey("host", "t1")); !ok || retained.identity != listed.Identity || retained.native != remoteCursor {
			t.Fatalf("ListItemCandidates retained state = (%+v, %v), want identity %+v and native %q", retained, ok, listed.Identity, remoteCursor)
		} else {
			assertPositions(t, "ListItemCandidates retained", retained.candidates)
		}
	})

	t.Run("ItemCandidatesFromRead", func(t *testing.T) {
		readSource := NewRemoteHubSource("host", nil, nil)
		readResult, err := readSource.ItemCandidatesFromRead(context.Background(), appwire.ThreadReadParams{Ref: "host:t1"}, appwire.ThreadReadResponse{
			Thread:      appwire.Thread{Turns: page.Data},
			OlderCursor: remoteCursor,
		})
		if err != nil {
			t.Fatalf("ItemCandidatesFromRead: %v", err)
		}
		if readResult.Exhausted {
			t.Fatal("ItemCandidatesFromRead reported Exhausted with a live remote cursor")
		}
		assertPositions(t, "ItemCandidatesFromRead", readResult.Candidates.Candidates)
		assertDecodesOldest(t, "ItemCandidatesFromRead", readResult.Candidates.OlderCursor, readResult.Identity)
		if retained, ok := readSource.itemPaging.peek(remoteItemPagingKey("host", "t1")); !ok || retained.identity != readResult.Identity || retained.native != remoteCursor {
			t.Fatalf("ItemCandidatesFromRead retained state = (%+v, %v), want identity %+v and native %q", retained, ok, readResult.Identity, remoteCursor)
		} else {
			assertPositions(t, "ItemCandidatesFromRead retained", retained.candidates)
		}
	})

	t.Run("ItemCandidatesFromLegacyPage", func(t *testing.T) {
		legacySource := NewRemoteHubSource("host", nil, nil)
		legacyResult, err := legacySource.ItemCandidatesFromLegacyPage(context.Background(), appwire.ThreadReadParams{Ref: "host:t1"}, appwire.ThreadReadResponse{
			Thread:      appwire.Thread{Turns: page.Data},
			OlderCursor: remoteCursor,
		})
		if err != nil {
			t.Fatalf("ItemCandidatesFromLegacyPage: %v", err)
		}
		if legacyResult.Exhausted {
			t.Fatal("ItemCandidatesFromLegacyPage reported Exhausted with a live remote cursor")
		}
		if legacyResult.Identity.ThreadRef == "" || legacyResult.Identity.Incarnation == "" || legacyResult.Identity.ProjectionVersion == 0 {
			t.Fatalf("ItemCandidatesFromLegacyPage identity = %+v, want complete identity", legacyResult.Identity)
		}
		assertPositions(t, "ItemCandidatesFromLegacyPage", legacyResult.Candidates.Candidates)
	})
}

// A continuation page carrying sparse within-entry positions merges into the
// retained window under the same controller identity and continues paging
// cleanly, including local replay after the remote cursor is exhausted.
func TestRemoteHubSourceAcceptsSparseRemoteContinuationPage(t *testing.T) {
	cursor5 := remoteItemCursor(t, 5)
	cursor4 := remoteItemCursorAt(t, appwire.ThreadItemPosition{Entry: 4, Item: 0})
	page2Positions := []appwire.ThreadItemPosition{
		{Entry: 4, Item: 0},
		{Entry: 4, Item: 2},
	}
	page3Positions := []appwire.ThreadItemPosition{
		{Entry: 2, Item: 1},
		{Entry: 3, Item: 0},
	}
	source, _ := newScriptedRemote(t, "host", func(_ string, params json.RawMessage) scriptedReply {
		var remote appwire.ThreadTurnsListParams
		if err := json.Unmarshal(params, &remote); err != nil {
			t.Errorf("decode turns params: %v", err)
		}
		if remote.Before != nil {
			return remoteWithoutBefore()
		}
		switch remote.Cursor {
		case "":
			return scriptedReply{result: itemPageWithKeyedEntries(cursor5, 5, 6, 7, 8)}
		case cursor5:
			return scriptedReply{result: itemPageWithItemPositions(cursor4, page2Positions...)}
		case cursor4:
			return scriptedReply{result: itemPageWithItemPositions("", page3Positions...)}
		default:
			t.Errorf("unexpected remote cursor %q", remote.Cursor)
			return scriptedReply{result: appwire.ThreadTurnsListResponse{}}
		}
	})

	first, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{Ref: "host:t1", ItemsView: "fragment"})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if first.Candidates.OlderCursor == "" {
		t.Fatalf("first page = %+v, want a live cursor", first)
	}

	second, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Cursor: first.Candidates.OlderCursor,
	})
	if err != nil {
		t.Fatalf("sparse continuation page: %v", err)
	}
	if second.Identity != first.Identity {
		t.Fatalf("continuation rotated identity from %+v to %+v", first.Identity, second.Identity)
	}
	if second.Exhausted || second.Candidates.OlderCursor == "" {
		t.Fatalf("second page = %+v, want a live cursor", second)
	}
	if len(second.Candidates.Candidates) != len(page2Positions) ||
		second.Candidates.Candidates[0].Position != page2Positions[0] ||
		second.Candidates.Candidates[1].Position != page2Positions[1] {
		t.Fatalf("second page candidates = %+v, want sparse positions %+v", second.Candidates.Candidates, page2Positions)
	}
	decodedSecond, err := appitempaging.DecodeCursor(second.Candidates.OlderCursor, first.Identity)
	if err != nil {
		t.Fatalf("decode second cursor: %v", err)
	}
	if decodedSecond != page2Positions[0] {
		t.Fatalf("second cursor boundary = %+v, want %+v", decodedSecond, page2Positions[0])
	}

	key := remoteItemPagingKey("host", "t1")
	retained, ok := source.itemPaging.peek(key)
	if !ok {
		t.Fatal("no retained paging state after sparse continuation")
	}
	wantMerged := []appwire.ThreadItemPosition{
		{Entry: 4, Item: 0},
		{Entry: 4, Item: 2},
		{Entry: 5, Item: 0},
		{Entry: 6, Item: 0},
		{Entry: 7, Item: 0},
		{Entry: 8, Item: 0},
	}
	if retained.identity != first.Identity || len(retained.candidates) != len(wantMerged) {
		t.Fatalf("retained window = (%+v, len=%d), want identity %+v and len=%d", retained.identity, len(retained.candidates), first.Identity, len(wantMerged))
	}
	for i, want := range wantMerged {
		if retained.candidates[i].Position != want {
			t.Fatalf("retained[%d].Position = %+v, want %+v", i, retained.candidates[i].Position, want)
		}
	}

	third, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Cursor: second.Candidates.OlderCursor,
	})
	if err != nil {
		t.Fatalf("third page after sparse continuation: %v", err)
	}
	if third.Identity != first.Identity {
		t.Fatalf("third page rotated identity from %+v to %+v", first.Identity, third.Identity)
	}
	if !third.Exhausted || third.Candidates.OlderCursor != "" {
		t.Fatalf("third page = %+v, want exhaustion", third)
	}
	if len(third.Candidates.Candidates) != len(page3Positions) ||
		third.Candidates.Candidates[0].Position != page3Positions[0] ||
		third.Candidates.Candidates[1].Position != page3Positions[1] {
		t.Fatalf("third page candidates = %+v, want %+v", third.Candidates.Candidates, page3Positions)
	}

	replayed, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Cursor: second.Candidates.OlderCursor,
	})
	if err != nil {
		t.Fatalf("replay cursor after exhausted sparse continuation: %v", err)
	}
	if !replayed.Exhausted || len(replayed.Candidates.Candidates) != len(page3Positions) ||
		replayed.Candidates.Candidates[0].Position != page3Positions[0] ||
		replayed.Candidates.Candidates[1].Position != page3Positions[1] {
		t.Fatalf("replayed candidates = %+v, want %+v", replayed.Candidates.Candidates, page3Positions)
	}
}

// itemEntryPositions reports the entry of every candidate, for asserting a
// served page or the remote page a test scripted.
func itemEntryPositions(candidates []appitempaging.TranscriptItemCandidate) []uint64 {
	entries := make([]uint64, 0, len(candidates))
	for _, candidate := range candidates {
		entries = append(entries, candidate.Position.Entry)
	}
	return entries
}

// sameItemEntries reports whether candidates carry exactly the wanted entries.
func sameItemEntries(candidates []appitempaging.TranscriptItemCandidate, want ...uint64) bool {
	if len(candidates) != len(want) {
		return false
	}
	for index, entry := range want {
		if candidates[index].Position.Entry != entry {
			return false
		}
	}
	return true
}

// A cursorless before is forwarded to the remote hub, which mints its own cursor
// at that boundary (#3176). The page is the continuation below the boundary the
// client named, so the retained identity must survive it: a page below the
// retained window does not rotate the incarnation, and a later continuation
// walks further down.
func TestRemoteHubSourceForwardsCursorlessBefore(t *testing.T) {
	firstCursor := remoteItemCursor(t, 10)
	beforeCursor := remoteItemCursor(t, 4)
	var forwarded *appwire.ThreadTurnsListParams
	source, _ := newScriptedRemote(t, "host", func(_ string, params json.RawMessage) scriptedReply {
		var remote appwire.ThreadTurnsListParams
		if err := json.Unmarshal(params, &remote); err != nil {
			t.Errorf("decode turns params: %v", err)
		}
		switch {
		case remote.Cursor == "" && remote.Before == nil:
			return scriptedReply{result: itemPageWithKeyedEntries(firstCursor, 10, 11, 12)}
		case remote.Cursor == "" && remote.Before != nil:
			forwarded = &remote
			return scriptedReply{result: itemPageWithKeyedEntries(beforeCursor, 4, 5, 6)}
		case remote.Cursor == beforeCursor:
			return scriptedReply{result: itemPageWithKeyedEntries("", 1, 2, 3)}
		default:
			t.Errorf("unexpected remote cursor %q", remote.Cursor)
			return scriptedReply{result: appwire.ThreadTurnsListResponse{}}
		}
	})

	first, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{Ref: "host:t1", ItemsView: "fragment"})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if forwarded != nil {
		t.Fatalf("a fresh page carried a before: %+v", forwarded)
	}

	before := appwire.ThreadItemPosition{Entry: 7}
	page, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Before: &before,
	})
	if err != nil {
		t.Fatalf("before page: %v", err)
	}
	if forwarded == nil {
		t.Fatal("the remote was not called for a cursorless before")
	}
	if forwarded.Before == nil || *forwarded.Before != before {
		t.Fatalf("forwarded before = %v, want %+v", forwarded.Before, before)
	}
	if forwarded.Cursor != "" {
		t.Fatalf("forwarded cursor = %q, want empty for a cursorless before", forwarded.Cursor)
	}
	if !sameItemEntries(page.Candidates.Candidates, 4, 5, 6) {
		t.Fatalf("before page = %v, want [4 5 6]", itemEntryPositions(page.Candidates.Candidates))
	}
	if page.Identity != first.Identity {
		t.Fatalf("before page identity = %+v, want the retained %+v (no rotation for other viewers)", page.Identity, first.Identity)
	}
	if page.Candidates.OlderCursor == "" {
		t.Fatalf("before page = %+v, want a live continuation cursor", page)
	}

	cont, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Cursor: page.Candidates.OlderCursor,
	})
	if err != nil {
		t.Fatalf("continuation below the before page: %v", err)
	}
	if !sameItemEntries(cont.Candidates.Candidates, 1, 2, 3) {
		t.Fatalf("continuation = %v, want [1 2 3]", itemEntryPositions(cont.Candidates.Candidates))
	}
	if cont.Identity != first.Identity {
		t.Fatalf("continuation identity = %+v, want the retained %+v", cont.Identity, first.Identity)
	}
	if !cont.Exhausted || cont.Candidates.OlderCursor != "" {
		t.Fatalf("continuation = %+v, want exhaustion", cont)
	}
}

// A before that names a position inside the retained window pages a region the
// window already overlaps. The page merges without contradiction, so the
// retained identity is kept and no observed item is duplicated.
func TestRemoteHubSourceCursorlessBeforeInsideTheRetainedWindow(t *testing.T) {
	firstCursor := remoteItemCursor(t, 10)
	source, _ := newScriptedRemote(t, "host", func(_ string, params json.RawMessage) scriptedReply {
		var remote appwire.ThreadTurnsListParams
		if err := json.Unmarshal(params, &remote); err != nil {
			t.Errorf("decode turns params: %v", err)
		}
		if remote.Cursor == "" && remote.Before != nil {
			if *remote.Before != (appwire.ThreadItemPosition{Entry: 12}) {
				t.Errorf("forwarded before = %+v, want entry 12", *remote.Before)
			}
			return scriptedReply{result: itemPageWithKeyedEntries(firstCursor, 10, 11)}
		}
		return scriptedReply{result: itemPageWithKeyedEntries(firstCursor, 10, 11, 12)}
	})

	first, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{Ref: "host:t1", ItemsView: "fragment"})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	before := appwire.ThreadItemPosition{Entry: 12}
	page, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Before: &before,
	})
	if err != nil {
		t.Fatalf("before page: %v", err)
	}
	if !sameItemEntries(page.Candidates.Candidates, 10, 11) {
		t.Fatalf("before page = %v, want [10 11]", itemEntryPositions(page.Candidates.Candidates))
	}
	if page.Identity != first.Identity {
		t.Fatalf("inside-window before rotated the identity: %+v, want %+v", page.Identity, first.Identity)
	}
}

// A before page that re-reports an observed position with a different item is a
// rewrite, not a continuation: the incarnation rotates so cursors minted
// against the replaced history fail closed.
func TestRemoteHubSourceCursorlessBeforeContradictionRotates(t *testing.T) {
	firstCursor := remoteItemCursor(t, 10)
	source, _ := newScriptedRemote(t, "host", func(_ string, params json.RawMessage) scriptedReply {
		var remote appwire.ThreadTurnsListParams
		if err := json.Unmarshal(params, &remote); err != nil {
			t.Errorf("decode turns params: %v", err)
		}
		if remote.Cursor == "" && remote.Before != nil {
			// itemPageWithPositions keys by per-page ordinal, so entry 11's
			// fingerprint differs from the retained page's keyed entries.
			return scriptedReply{result: itemPageWithPositions("", 11)}
		}
		return scriptedReply{result: itemPageWithKeyedEntries(firstCursor, 10, 11, 12)}
	})

	first, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{Ref: "host:t1", ItemsView: "fragment"})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	before := appwire.ThreadItemPosition{Entry: 12}
	page, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Before: &before,
	})
	if err != nil {
		t.Fatalf("before page: %v", err)
	}
	if page.Identity.Incarnation == first.Identity.Incarnation {
		t.Fatalf("contradicting before page kept incarnation %q, want a rotation", page.Identity.Incarnation)
	}
}

// A hub older than the before field decodes the request without it and refuses
// with invalid params. That refusal is the same one a cursorless before got
// before this source could forward one, not the remote's own wording.
func TestRemoteHubSourceCursorlessBeforeOlderRemoteRefusal(t *testing.T) {
	source, _ := newScriptedRemote(t, "host", func(method string, params json.RawMessage) scriptedReply {
		if method != appwire.MethodThreadTurnsList {
			return scriptedReply{result: appwire.ThreadTurnsListResponse{}}
		}
		var remote appwire.ThreadTurnsListParams
		if err := json.Unmarshal(params, &remote); err != nil {
			t.Errorf("decode turns params: %v", err)
		}
		// An older hub never saw Before, so it decodes Cursor=="" and refuses.
		return scriptedReply{wireErr: &appwire.WireError{
			Code:    appwire.CodeInvalidParams,
			Message: "cursor or before is required for thread/turns/list",
		}}
	})
	before := appwire.ThreadItemPosition{Entry: 7}
	_, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Before: &before,
	})
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInvalidParams {
		t.Fatalf("older remote refusing before: error = %T %v, want invalid params", err, err)
	}
	if !strings.Contains(wireErr.Message, "before without a cursor is not supported for a thread on another host") {
		t.Fatalf("older remote refusing before: message = %q, want the cursorless-before refusal", wireErr.Message)
	}
}

// A newer remote that understands the before field can still refuse for an
// unrelated reason. That refusal is the remote's own and must pass through, not
// be rewritten as the older-hub cursorless-before refusal.
func TestRemoteHubSourceCursorlessBeforeKeepsUnrelatedInvalidParams(t *testing.T) {
	source, _ := newScriptedRemote(t, "host", func(method string, _ json.RawMessage) scriptedReply {
		if method == appwire.MethodThreadTurnsList {
			return scriptedReply{wireErr: &appwire.WireError{
				Code:    appwire.CodeInvalidParams,
				Message: "invalid ref: host:missing",
			}}
		}
		return scriptedReply{result: appwire.ThreadTurnsListResponse{}}
	})
	before := appwire.ThreadItemPosition{Entry: 7}
	_, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Before: &before,
	})
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInvalidParams {
		t.Fatalf("unrelated invalid params: error = %T %v, want invalid params", err, err)
	}
	if !strings.Contains(wireErr.Message, "invalid ref: host:missing") {
		t.Fatalf("unrelated invalid params: message = %q, want the remote's own message", wireErr.Message)
	}
}

// The unknown-field matcher is exact: an unrelated field whose name merely ends
// in "before" (not_before) is the remote's own refusal and passes through.
func TestRemoteHubSourceCursorlessBeforeKeepsUnrelatedUnknownField(t *testing.T) {
	source, _ := newScriptedRemote(t, "host", func(method string, _ json.RawMessage) scriptedReply {
		if method == appwire.MethodThreadTurnsList {
			return scriptedReply{wireErr: &appwire.WireError{
				Code:    appwire.CodeInvalidParams,
				Message: `json: unknown field "not_before"`,
			}}
		}
		return scriptedReply{result: appwire.ThreadTurnsListResponse{}}
	})
	before := appwire.ThreadItemPosition{Entry: 7}
	_, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Before: &before,
	})
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInvalidParams {
		t.Fatalf("unrelated unknown field: error = %T %v, want invalid params", err, err)
	}
	if !strings.Contains(wireErr.Message, `unknown field "not_before"`) {
		t.Fatalf("unrelated unknown field: message = %q, want the remote's own message", wireErr.Message)
	}
}

// A page fetched before a boundary must report only items older than it. A
// remote with inclusive semantics that returns the boundary item is clipped to
// the boundary rather than having it retained or served as older, and a
// non-empty page with nothing older than the boundary is stale, exactly as the
// cursor path answers.
func TestRemoteHubSourceCursorlessBeforeClipsToTheBoundary(t *testing.T) {
	firstCursor := remoteItemCursor(t, 10)
	cursorAtEleven := remoteItemCursor(t, 11)
	source, _ := newScriptedRemote(t, "host", func(_ string, params json.RawMessage) scriptedReply {
		var remote appwire.ThreadTurnsListParams
		if err := json.Unmarshal(params, &remote); err != nil {
			t.Errorf("decode turns params: %v", err)
		}
		if remote.Cursor == "" && remote.Before != nil {
			// An inclusive page names the boundary item (12) it must not serve.
			return scriptedReply{result: itemPageWithKeyedEntries(cursorAtEleven, 11, 12)}
		}
		return scriptedReply{result: itemPageWithKeyedEntries(firstCursor, 10, 11, 12)}
	})

	first, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{Ref: "host:t1", ItemsView: "fragment"})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	boundary := appwire.ThreadItemPosition{Entry: 12}
	page, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Before: &boundary,
	})
	if err != nil {
		t.Fatalf("inclusive before page: %v", err)
	}
	if !sameItemEntries(page.Candidates.Candidates, 11) {
		t.Fatalf("clipped before page = %v, want [11] (the boundary item 12 dropped)", itemEntryPositions(page.Candidates.Candidates))
	}
	if page.Identity != first.Identity {
		t.Fatalf("clipped before page identity = %+v, want the retained %+v", page.Identity, first.Identity)
	}

	// Nothing older than the boundary: a non-empty page at or above it is stale.
	beforeFirst := appwire.ThreadItemPosition{Entry: 9}
	_, err = source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Before: &beforeFirst,
	})
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInvalidParams || !strings.Contains(wireErr.Message, "stale") {
		t.Fatalf("before page with nothing older: error = %T %v, want a stale cursor", err, err)
	}
}

// An older hub under strict decoding rejects the unknown before field with
// `json: unknown field "before"`; that shape is rewritten to the same refusal
// as the missing-cursor shape.
func TestRemoteHubSourceCursorlessBeforeStrictDecodeRefusal(t *testing.T) {
	source, _ := newScriptedRemote(t, "host", func(method string, _ json.RawMessage) scriptedReply {
		if method == appwire.MethodThreadTurnsList {
			return scriptedReply{wireErr: &appwire.WireError{
				Code:    appwire.CodeInvalidParams,
				Message: `json: unknown field "before"`,
			}}
		}
		return scriptedReply{result: appwire.ThreadTurnsListResponse{}}
	})
	before := appwire.ThreadItemPosition{Entry: 7}
	_, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Before: &before,
	})
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInvalidParams {
		t.Fatalf("strict-decode older remote: error = %T %v, want invalid params", err, err)
	}
	if !strings.Contains(wireErr.Message, "before without a cursor is not supported for a thread on another host") {
		t.Fatalf("strict-decode older remote: message = %q, want the cursorless-before refusal", wireErr.Message)
	}
}

// An inclusive remote can re-report the boundary item. When that item changed,
// the contradiction is a rewrite under the retained identity and must rotate the
// incarnation even though the boundary item is clipped out of the served page.
func TestRemoteHubSourceCursorlessBeforeBoundaryRewriteRotates(t *testing.T) {
	firstCursor := remoteItemCursor(t, 10)
	cursorAtEleven := remoteItemCursor(t, 11)
	source, _ := newScriptedRemote(t, "host", func(_ string, params json.RawMessage) scriptedReply {
		var remote appwire.ThreadTurnsListParams
		if err := json.Unmarshal(params, &remote); err != nil {
			t.Errorf("decode turns params: %v", err)
		}
		if remote.Cursor == "" && remote.Before != nil {
			// Item 11 still matches the retained page, but the boundary item 12
			// was rewritten: the contradiction is at the boundary.
			return scriptedReply{result: appwire.ThreadTurnsListResponse{
				Data: []appwire.Turn{{ID: "turn-1", Items: []appwire.ThreadItem{
					{Type: "text", ID: "item-11", TranscriptKey: "key-11", Position: &appwire.ThreadItemPosition{Entry: 11}},
					{Type: "text", ID: "item-12", TranscriptKey: "rewritten-12", Position: &appwire.ThreadItemPosition{Entry: 12}},
				}}},
				NextCursor: cursorAtEleven,
			}}
		}
		return scriptedReply{result: itemPageWithKeyedEntries(firstCursor, 10, 11, 12)}
	})
	first, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{Ref: "host:t1", ItemsView: "fragment"})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	boundary := appwire.ThreadItemPosition{Entry: 12}
	page, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Before: &boundary,
	})
	if err != nil {
		t.Fatalf("boundary-rewrite page: %v", err)
	}
	if !sameItemEntries(page.Candidates.Candidates, 11) {
		t.Fatalf("served candidates = %v, want [11]", itemEntryPositions(page.Candidates.Candidates))
	}
	if page.Identity.Incarnation == first.Identity.Incarnation {
		t.Fatalf("boundary rewrite kept incarnation %q, want a rotation", page.Identity.Incarnation)
	}
}

// A cursorless before far below the retained window returns an empty page. That
// emptiness says nothing about the region between the boundary and the retained
// window, so the retained continuation cursor must survive: a later continuation
// from the window must still reach the remote instead of going stale.
func TestRemoteHubSourceCursorlessBeforeBelowWindowKeepsRetainedCursor(t *testing.T) {
	firstCursor := remoteItemCursor(t, 10)
	belowCursor := remoteItemCursor(t, 7)
	continuations := 0
	source, _ := newScriptedRemote(t, "host", func(_ string, params json.RawMessage) scriptedReply {
		var remote appwire.ThreadTurnsListParams
		if err := json.Unmarshal(params, &remote); err != nil {
			t.Errorf("decode turns params: %v", err)
		}
		switch {
		case remote.Cursor == "" && remote.Before == nil:
			return scriptedReply{result: itemPageWithKeyedEntries(firstCursor, 10, 11, 12)}
		case remote.Cursor == "" && remote.Before != nil:
			// The remote has nothing older than the far boundary.
			return scriptedReply{result: appwire.ThreadTurnsListResponse{}}
		case remote.Cursor == firstCursor:
			continuations++
			return scriptedReply{result: itemPageWithKeyedEntries(belowCursor, 7, 8, 9)}
		default:
			t.Errorf("unexpected remote cursor %q", remote.Cursor)
			return scriptedReply{result: appwire.ThreadTurnsListResponse{}}
		}
	})
	first, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{Ref: "host:t1", ItemsView: "fragment"})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if first.Candidates.OlderCursor == "" {
		t.Fatalf("first page = %+v, want a live cursor", first)
	}

	far := appwire.ThreadItemPosition{Entry: 5}
	empty, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Before: &far,
	})
	if err != nil {
		t.Fatalf("far before page: %v", err)
	}
	if !empty.Exhausted || len(empty.Candidates.Candidates) != 0 {
		t.Fatalf("far before page = %+v, want an empty exhausted page", empty)
	}

	cont, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Cursor: first.Candidates.OlderCursor,
	})
	if err != nil {
		t.Fatalf("continuation after a far before: %v", err)
	}
	if continuations != 1 {
		t.Fatalf("remote continuations = %d, want the retained cursor to still reach the remote", continuations)
	}
	if !sameItemEntries(cont.Candidates.Candidates, 7, 8, 9) {
		t.Fatalf("continuation = %v, want [7 8 9]", itemEntryPositions(cont.Candidates.Candidates))
	}
}

// A non-empty before page that is exhausted on its own (nothing below it) still
// must not discard the retained continuation cursor, and must not advertise a
// continuation for itself: nothing follows the page. A later continuation from
// the retained window must still reach the remote.
func TestRemoteHubSourceCursorlessBeforeNonEmptyExhaustedKeepsRetainedCursor(t *testing.T) {
	firstCursor := remoteItemCursor(t, 10)
	belowCursor := remoteItemCursor(t, 7)
	continuations := 0
	source, _ := newScriptedRemote(t, "host", func(_ string, params json.RawMessage) scriptedReply {
		var remote appwire.ThreadTurnsListParams
		if err := json.Unmarshal(params, &remote); err != nil {
			t.Errorf("decode turns params: %v", err)
		}
		switch {
		case remote.Cursor == "" && remote.Before == nil:
			return scriptedReply{result: itemPageWithKeyedEntries(firstCursor, 10, 11, 12)}
		case remote.Cursor == "" && remote.Before != nil:
			// Non-empty but exhausted: the remote reached the thread bottom below
			// the far boundary.
			return scriptedReply{result: itemPageWithKeyedEntries("", 1, 2)}
		case remote.Cursor == firstCursor:
			continuations++
			return scriptedReply{result: itemPageWithKeyedEntries(belowCursor, 7, 8, 9)}
		default:
			t.Errorf("unexpected remote cursor %q", remote.Cursor)
			return scriptedReply{result: appwire.ThreadTurnsListResponse{}}
		}
	})
	first, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{Ref: "host:t1", ItemsView: "fragment"})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if first.Candidates.OlderCursor == "" {
		t.Fatalf("first page = %+v, want a live cursor", first)
	}

	far := appwire.ThreadItemPosition{Entry: 5}
	page, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Before: &far,
	})
	if err != nil {
		t.Fatalf("far non-empty before page: %v", err)
	}
	if !page.Exhausted || page.Candidates.OlderCursor != "" {
		t.Fatalf("far non-empty before page = %+v, want exhausted with no continuation", page)
	}
	if !sameItemEntries(page.Candidates.Candidates, 1, 2) {
		t.Fatalf("far non-empty before page = %v, want [1 2]", itemEntryPositions(page.Candidates.Candidates))
	}

	cont, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Cursor: first.Candidates.OlderCursor,
	})
	if err != nil {
		t.Fatalf("continuation after a non-empty exhausted far before: %v", err)
	}
	if continuations != 1 {
		t.Fatalf("remote continuations = %d, want the retained cursor to still reach the remote", continuations)
	}
	if !sameItemEntries(cont.Candidates.Candidates, 7, 8, 9) {
		t.Fatalf("continuation = %v, want [7 8 9]", itemEntryPositions(cont.Candidates.Candidates))
	}
}

// A page carrying only the inclusive boundary item serves nothing, but if that
// item was rewritten the retained incarnation must still rotate so cursors that
// pinned the replaced history fail closed instead of being served from it.
func TestRemoteHubSourceCursorlessBeforeBoundaryOnlyRewriteInvalidates(t *testing.T) {
	firstCursor := remoteItemCursor(t, 10)
	continuations := 0
	source, _ := newScriptedRemote(t, "host", func(_ string, params json.RawMessage) scriptedReply {
		var remote appwire.ThreadTurnsListParams
		if err := json.Unmarshal(params, &remote); err != nil {
			t.Errorf("decode turns params: %v", err)
		}
		switch {
		case remote.Cursor == "" && remote.Before != nil:
			return scriptedReply{result: appwire.ThreadTurnsListResponse{
				Data: []appwire.Turn{{ID: "turn-1", Items: []appwire.ThreadItem{{
					Type: "text", ID: "item-12", TranscriptKey: "rewritten-12", Position: &appwire.ThreadItemPosition{Entry: 12},
				}}}},
			}}
		case remote.Cursor == firstCursor:
			continuations++
			return scriptedReply{result: itemPageWithKeyedEntries("", 7, 8, 9)}
		default:
			return scriptedReply{result: itemPageWithKeyedEntries(firstCursor, 10, 11, 12)}
		}
	})
	first, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{Ref: "host:t1", ItemsView: "fragment"})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if first.Candidates.OlderCursor == "" {
		t.Fatalf("first page = %+v, want a live cursor", first)
	}

	boundary := appwire.ThreadItemPosition{Entry: 12}
	_, err = source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Before: &boundary,
	})
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) || !strings.Contains(wireErr.Message, "stale") {
		t.Fatalf("boundary-only rewrite: error = %T %v, want a stale cursor", err, err)
	}

	// The rewrite rotated the incarnation, so the cursor minted against the
	// replaced history is stale and the remote is never asked to continue it.
	if _, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Cursor: first.Candidates.OlderCursor,
	}); err == nil {
		t.Fatal("a cursor minted before the boundary rewrite was still served")
	}
	if continuations != 0 {
		t.Fatalf("remote continuations = %d, want the rewritten cursor to fail closed", continuations)
	}
}

// A cursorless before with no retained window still forwards: the remote mints
// its own cursor and the controller records the page under a fresh identity.
func TestRemoteHubSourceCursorlessBeforeWithoutRetainedWindow(t *testing.T) {
	beforeCursor := remoteItemCursor(t, 4)
	source, _ := newScriptedRemote(t, "host", func(_ string, params json.RawMessage) scriptedReply {
		var remote appwire.ThreadTurnsListParams
		if err := json.Unmarshal(params, &remote); err != nil {
			t.Errorf("decode turns params: %v", err)
		}
		return scriptedReply{result: itemPageWithKeyedEntries(beforeCursor, 4, 5, 6)}
	})
	before := appwire.ThreadItemPosition{Entry: 7}
	page, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Before: &before,
	})
	if err != nil {
		t.Fatalf("before page without a retained window: %v", err)
	}
	if !sameItemEntries(page.Candidates.Candidates, 4, 5, 6) {
		t.Fatalf("before page = %v, want [4 5 6]", itemEntryPositions(page.Candidates.Candidates))
	}
	if page.Identity.ThreadRef == "" || page.Identity.Incarnation == "" || page.Identity.ProjectionVersion == 0 {
		t.Fatalf("identity = %+v, want a complete controller-owned identity", page.Identity)
	}
}

// remoteTranscript scripts a remote hub that pages one transcript by cursor or
// by a bare boundary, so a test can change recorded items between two reads.
type remoteTranscript struct {
	mu       sync.Mutex
	items    []appwire.ThreadItem
	turn     appwire.Turn
	noBefore bool
}

func (r *remoteTranscript) settle(entry uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.turn.Status = appwire.TurnStatusCompleted
	r.turn.Version = 20
	for index := range r.items {
		if r.items[index].Position.Entry == entry {
			r.items[index].Status = appwire.TurnStatusCompleted
			r.items[index].Output = "result"
			r.items[index].Version = 20
		}
	}
}

func (r *remoteTranscript) answer(t *testing.T) func(string, json.RawMessage) scriptedReply {
	t.Helper()
	return func(_ string, raw json.RawMessage) scriptedReply {
		var params appwire.ThreadTurnsListParams
		if err := json.Unmarshal(raw, &params); err != nil {
			t.Errorf("decode turns params: %v", err)
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if params.Before != nil && r.noBefore {
			return remoteWithoutBefore()
		}
		end := len(r.items)
		before := params.Before
		if params.Cursor != "" {
			position, err := appitempaging.DecodeCursor(params.Cursor, remoteCursorIdentity())
			if err != nil {
				t.Errorf("decode remote cursor: %v", err)
			}
			before = &position
		}
		if before != nil {
			for end > 0 && appitempaging.ComparePosition(*r.items[end-1].Position, *before) >= 0 {
				end--
			}
		}
		start := max(0, end-params.ItemLimit)
		turn := r.turn
		turn.Items = append([]appwire.ThreadItem(nil), r.items[start:end]...)
		page := appwire.ThreadTurnsListResponse{Data: []appwire.Turn{turn}}
		if start > 0 {
			page.NextCursor = remoteItemCursor(t, r.items[start].Position.Entry)
		}
		return scriptedReply{result: page}
	}
}

func newRunningRemoteTranscript() *remoteTranscript {
	transcript := &remoteTranscript{turn: appwire.Turn{ID: "turn-1", Status: appwire.TurnStatusInProgress, Version: 6}}
	for entry := uint64(1); entry <= 6; entry++ {
		transcript.items = append(transcript.items, appwire.ThreadItem{
			Type: "commandExecution", ID: fmt.Sprintf("item-%d", entry), TranscriptKey: fmt.Sprintf("key-%d", entry),
			Position: &appwire.ThreadItemPosition{Entry: entry}, Version: entry, Status: appwire.TurnStatusInProgress,
		})
	}
	return transcript
}

func requireItemPage(t *testing.T, source *RemoteHubSource, cursor string, limit int) ItemCandidateResult {
	t.Helper()
	page, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Cursor: cursor, ItemLimit: limit,
	})
	if err != nil {
		t.Fatalf("item page: %v", err)
	}
	return page
}

func requireSettledEntry(t *testing.T, page ItemCandidateResult, entry uint64) {
	t.Helper()
	candidate, ok := remoteCandidateAt(page.Candidates.Candidates, appwire.ThreadItemPosition{Entry: entry})
	if !ok {
		t.Fatalf("page %+v lacks entry %d", page.Candidates.Candidates, entry)
	}
	if candidate.Item.Status != appwire.TurnStatusCompleted || candidate.Item.Output != "result" || candidate.Item.Version != 20 {
		t.Errorf("entry %d item = %+v, want the item as recorded now", entry, candidate.Item)
	}
	if candidate.Turn.Status != appwire.TurnStatusCompleted || candidate.Turn.Version != 20 {
		t.Errorf("entry %d turn = %+v, want the turn as recorded now", entry, candidate.Turn)
	}
}

// One viewer's walk to the oldest page must not freeze that history for the
// next viewer: an item recorded as running then is read again once it settles,
// under the cursor minted before.
func TestRemoteHubSourceCompleteWindowContinuationReadsSettledItems(t *testing.T) {
	transcript := newRunningRemoteTranscript()
	source, _ := newScriptedRemote(t, "host", transcript.answer(t))
	first := requireItemPage(t, source, "", 2)
	oldest := requireItemPage(t, source, first.Candidates.OlderCursor, 10)
	if !oldest.Exhausted {
		t.Fatalf("oldest page = %+v, want exhaustion", oldest)
	}

	transcript.settle(2)

	again := requireItemPage(t, source, first.Candidates.OlderCursor, 10)
	if again.Identity != first.Identity {
		t.Fatalf("identity = %+v, want the retained %+v", again.Identity, first.Identity)
	}
	requireSettledEntry(t, again, 2)

	// A smaller page under the same cursor continues to the oldest item.
	partial := requireItemPage(t, source, first.Candidates.OlderCursor, 2)
	if partial.Exhausted {
		t.Fatalf("partial page = %+v, want a continuation", partial)
	}
	requireSettledEntry(t, requireItemPage(t, source, partial.Candidates.OlderCursor, 2), 2)
}

// The window answers alone only while its host is away or cannot take a bare
// boundary, and then with the newest copy it observed, not the first.
func TestRemoteHubSourceRetainedWindowKeepsNewestObservation(t *testing.T) {
	for _, name := range []string{"detached", "peer without before"} {
		t.Run(name, func(t *testing.T) {
			transcript := newRunningRemoteTranscript()
			client, _ := newScriptedClient(t, transcript.answer(t))
			attached := true
			source := NewRemoteHubSource("host", nil, nil)
			source.SetHostClientIfAttached(func(string) (*appwire.Client, bool) { return client, attached })
			first := requireItemPage(t, source, "", 10)
			cursor, err := appitempaging.EncodeCursor(first.Identity, appwire.ThreadItemPosition{Entry: 5})
			if err != nil {
				t.Fatalf("encode cursor: %v", err)
			}
			transcript.settle(2)
			requireItemPage(t, source, "", 10)
			if name == "detached" {
				attached = false
			} else {
				transcript.mu.Lock()
				transcript.noBefore = true
				transcript.mu.Unlock()
			}
			requireSettledEntry(t, requireItemPage(t, source, cursor, 10), 2)

			// A read that began before the item settled can arrive after it.
			late := newRunningRemoteTranscript()
			turn := late.turn
			turn.Items = late.items
			if _, err := source.ItemCandidatesFromRead(context.Background(), appwire.ThreadReadParams{Ref: "host:t1"},
				appwire.ThreadReadResponse{Thread: appwire.Thread{Turns: []appwire.Turn{turn}}}); err != nil {
				t.Fatalf("late read: %v", err)
			}
			page := requireItemPage(t, source, cursor, 10)
			requireSettledEntry(t, page, 2)
			for _, candidate := range page.Candidates.Candidates {
				if candidate.Turn.Status != appwire.TurnStatusCompleted {
					t.Errorf("entry %d turn = %+v, want the newest observed turn", candidate.Position.Entry, candidate.Turn)
				}
			}
		})
	}
}

// attachableTranscript is a source over a scripted transcript whose connection a
// test can drop.
func attachableTranscript(t *testing.T, transcript *remoteTranscript) (source *RemoteHubSource, detach func()) {
	t.Helper()
	client, _ := newScriptedClient(t, transcript.answer(t))
	attached := true
	source = NewRemoteHubSource("host", nil, nil)
	source.SetHostClientIfAttached(func(string) (*appwire.Client, bool) { return client, attached })
	return source, func() { attached = false }
}

func requireEntries(t *testing.T, page ItemCandidateResult, want ...uint64) {
	t.Helper()
	if !sameItemEntries(page.Candidates.Candidates, want...) {
		t.Fatalf("page entries = %v, want %v", itemEntryPositions(page.Candidates.Candidates), want)
	}
}

func itemPageBefore(t *testing.T, source *RemoteHubSource, entry uint64, limit int) ItemCandidateResult {
	t.Helper()
	page, err := source.ListItemCandidates(t.Context(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Before: &appwire.ThreadItemPosition{Entry: entry}, ItemLimit: limit,
	})
	if err != nil {
		t.Fatalf("page before entry %d: %v", entry, err)
	}
	return page
}

// A page read out of a window that reaches the oldest item takes nothing out of
// it: the viewer of that page, and every other one, can go on without the host.
func TestRemoteHubSourceSmallPageLeavesACompleteWindowAnswerable(t *testing.T) {
	for name, read := range map[string]func(*testing.T, *RemoteHubSource, string) ItemCandidateResult{
		"by cursor": func(t *testing.T, source *RemoteHubSource, cursor string) ItemCandidateResult {
			return requireItemPage(t, source, cursor, 2)
		},
		"by boundary": func(t *testing.T, source *RemoteHubSource, _ string) ItemCandidateResult {
			return itemPageBefore(t, source, 5, 2)
		},
	} {
		t.Run(name, func(t *testing.T) {
			transcript := newRunningRemoteTranscript()
			source, detach := attachableTranscript(t, transcript)
			tail := requireItemPage(t, source, "", 2)
			if oldest := requireItemPage(t, source, tail.Candidates.OlderCursor, 10); !oldest.Exhausted {
				t.Fatalf("oldest page = %+v, want exhaustion", oldest)
			}
			small := read(t, source, tail.Candidates.OlderCursor)
			requireEntries(t, small, 3, 4)
			if small.Exhausted {
				t.Fatalf("small page = %+v, want a continuation", small)
			}

			// The connected host still answers for the window.
			transcript.settle(2)
			next := requireItemPage(t, source, small.Candidates.OlderCursor, 1)
			requireSettledEntry(t, next, 2)

			detach()
			rest := requireItemPage(t, source, small.Candidates.OlderCursor, 10)
			requireEntries(t, rest, 1, 2)
			if !rest.Exhausted {
				t.Fatalf("rest = %+v, want exhaustion", rest)
			}
			requireEntries(t, requireItemPage(t, source, next.Candidates.OlderCursor, 10), 1)
			requireEntries(t, requireItemPage(t, source, tail.Candidates.OlderCursor, 10), 1, 2, 3, 4)
		})
	}
}

// A page that names items the window never held needs its host back: the window
// must neither skip them nor call itself the whole history.
func TestRemoteHubSourcePageWithUnreadItemsBelowNeedsItsHost(t *testing.T) {
	for _, tc := range []struct {
		name string
		// The first read finds the entries from through to, a later one 1 to 6.
		from, to uint64
		before   uint64
		want     []uint64
	}{
		{name: "older than the window", from: 3, to: 6, before: 5, want: []uint64{3, 4}},
		{name: "between the window and the page", from: 1, to: 2, before: 7, want: []uint64{5, 6}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transcript := newRunningRemoteTranscript()
			all := transcript.items
			transcript.items = all[tc.from-1 : tc.to]
			source, detach := attachableTranscript(t, transcript)
			if window := requireItemPage(t, source, "", 10); !window.Exhausted {
				t.Fatalf("window = %+v, want exhaustion", window)
			}
			transcript.mu.Lock()
			transcript.items = all
			transcript.mu.Unlock()

			page := itemPageBefore(t, source, tc.before, 2)
			requireEntries(t, page, tc.want...)
			detach()
			_, err := source.ListItemCandidates(t.Context(), appwire.ThreadTurnsListParams{
				Ref: "host:t1", ItemsView: "fragment", Cursor: page.Candidates.OlderCursor, ItemLimit: 10,
			})
			if wire, ok := errors.AsType[appwire.WireError](err); !ok || wire.Code != appwire.CodeUnavailable {
				t.Fatalf("continuation without the host = %v, want code %d", err, appwire.CodeUnavailable)
			}
		})
	}
}
