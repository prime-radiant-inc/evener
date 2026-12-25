package appsource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"primeradiant.com/evener/appwire"
)

// observedItem is one item of an observed turn page: its entry position, the
// version its content was read at, and its status.
type observedItem struct {
	entry   uint64
	version uint64
	status  string
}

// observedTurnPage builds one page of a single turn read when the turn stood at
// version with the given status and token total.
func observedTurnPage(cursor string, version uint64, status string, tokens int64, items ...observedItem) appwire.ThreadTurnsListResponse {
	turn := appwire.Turn{ID: "turn-1", Status: status, Version: version, Usage: &appwire.EvenerUsage{TotalTokens: tokens}}
	for _, item := range items {
		turn.Items = append(turn.Items, appwire.ThreadItem{
			Type:          "commandExecution",
			ID:            fmt.Sprintf("item-%d", item.entry),
			TranscriptKey: fmt.Sprintf("key-%d", item.entry),
			Position:      &appwire.ThreadItemPosition{Entry: item.entry},
			Version:       item.version,
			Status:        item.status,
		})
	}
	return appwire.ThreadTurnsListResponse{Data: []appwire.Turn{turn}, NextCursor: cursor}
}

// observedRemote is a remote hub whose replies a test scripts in order and
// whose connection it can drop.
type observedRemote struct {
	source   *RemoteHubSource
	calls    func() []remoteCall
	replies  []scriptedReply
	attached bool
}

func newObservedRemote(t *testing.T, replies ...scriptedReply) *observedRemote {
	t.Helper()
	remote := &observedRemote{replies: replies, attached: true}
	next := 0
	client, calls := newScriptedClient(t, func(string, json.RawMessage) scriptedReply {
		if next >= len(remote.replies) {
			t.Errorf("unexpected remote request %d", next+1)
			return scriptedReply{wireErr: &appwire.WireError{Code: appwire.CodeInternalError}}
		}
		next++
		return remote.replies[next-1]
	})
	remote.calls = calls
	remote.source = NewRemoteHubSource("host", nil, func(context.Context, string) (*appwire.Client, error) {
		t.Error("a retained window must not dial its host")
		return nil, errors.New("unreachable")
	})
	remote.source.SetHostClientIfAttached(func(string) (*appwire.Client, bool) {
		return client, remote.attached
	})
	return remote
}

func (r *observedRemote) list(t *testing.T, cursor string) ItemCandidateResult {
	t.Helper()
	result, err := r.source.ListItemCandidates(t.Context(), appwire.ThreadTurnsListParams{Ref: "host:t1", ItemsView: "fragment", Cursor: cursor})
	if err != nil {
		t.Fatalf("list item candidates: %v", err)
	}
	return result
}

func requireObservedItems(t *testing.T, result ItemCandidateResult, want ...observedItem) {
	t.Helper()
	got := make([]observedItem, 0, len(result.Candidates.Candidates))
	for _, candidate := range result.Candidates.Candidates {
		got = append(got, observedItem{entry: candidate.Position.Entry, version: candidate.Item.Version, status: candidate.Item.Status})
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("served items = %+v, want %+v", got, want)
	}
}

func requireObservedTurn(t *testing.T, result ItemCandidateResult, version uint64, status string, tokens int64) {
	t.Helper()
	for _, candidate := range result.Candidates.Candidates {
		turn := candidate.Turn
		if turn.Version != version || turn.Status != status || turn.Usage == nil || turn.Usage.TotalTokens != tokens {
			t.Fatalf("turn served with entry %d = version %d, status %q, usage %+v; want version %d, status %q, %d tokens",
				candidate.Position.Entry, turn.Version, turn.Status, turn.Usage, version, status, tokens)
		}
	}
}

// Items and turns change in place while they run, so a window built from pages
// read at different moments serves each item as last observed, and every item
// of a turn under the turn's newest facts, whichever page carried them.
func TestRemoteHubSourceRetainedWindowServesNewestObservedCopies(t *testing.T) {
	running, done := appwire.TurnStatusInProgress, appwire.TurnStatusCompleted
	remote := newObservedRemote(t,
		scriptedReply{result: observedTurnPage("", 7, running, 300, observedItem{1, 2, done}, observedItem{2, 7, running})},
		scriptedReply{result: observedTurnPage(remoteItemCursor(t, 2), 10, running, 500, observedItem{2, 9, done}, observedItem{3, 10, done})},
		scriptedReply{result: observedTurnPage("", 15, done, 900, observedItem{1, 2, done})},
	)
	remote.list(t, "")
	tail := remote.list(t, "")
	remote.list(t, tail.Candidates.OlderCursor)
	remote.attached = false

	served := remote.list(t, inverseCursor(t, tail.Identity, appwire.ThreadItemPosition{Entry: 3}))
	requireObservedItems(t, served, observedItem{1, 2, done}, observedItem{2, 9, done})
	requireObservedTurn(t, served, 15, done, 900)
}

// A thread read is materialized before the paging lock is taken, so it can be
// recorded after a newer page. The higher version wins; copies whose versions
// do not order them are taken in the order they were observed.
func TestRemoteHubSourceRetainedWindowOrdersCopiesByVersion(t *testing.T) {
	running, done := appwire.TurnStatusInProgress, appwire.TurnStatusCompleted
	for _, test := range []struct {
		name                                  string
		first, second, want                   observedItem
		firstTokens, secondTokens, wantTokens int64
	}{
		{name: "newer read", first: observedItem{2, 7, running}, second: observedItem{2, 9, done}, want: observedItem{2, 9, done}, firstTokens: 300, secondTokens: 900, wantTokens: 900},
		{name: "older read", first: observedItem{2, 9, done}, second: observedItem{2, 7, running}, want: observedItem{2, 9, done}, firstTokens: 900, secondTokens: 300, wantTokens: 900},
		{name: "unversioned live copy", first: observedItem{2, 9, done}, second: observedItem{2, 0, running}, want: observedItem{2, 9, done}, firstTokens: 900, secondTokens: 300, wantTokens: 900},
		{name: "remote without versions", first: observedItem{2, 0, running}, second: observedItem{2, 0, done}, want: observedItem{2, 0, done}, firstTokens: 300, secondTokens: 900, wantTokens: 900},
	} {
		t.Run(test.name, func(t *testing.T) {
			page := func(item observedItem, tokens int64) appwire.ThreadTurnsListResponse {
				return observedTurnPage("", item.version, item.status, tokens, item, observedItem{3, 1, done})
			}
			remote := newObservedRemote(t, scriptedReply{result: page(test.first, test.firstTokens)})
			first := remote.list(t, "")
			if _, err := remote.source.ItemCandidatesFromRead(t.Context(), appwire.ThreadReadParams{Ref: "host:t1"},
				appwire.ThreadReadResponse{Thread: appwire.Thread{Turns: page(test.second, test.secondTokens).Data}}); err != nil {
				t.Fatalf("record read: %v", err)
			}
			remote.attached = false

			served := remote.list(t, inverseCursor(t, first.Identity, appwire.ThreadItemPosition{Entry: 3}))
			requireObservedItems(t, served, test.want)
			requireObservedTurn(t, served, test.want.version, test.want.status, test.wantTokens)
		})
	}
}

// A complete window that retains running work asks the host how that work
// ended: no later page is bound to observe it again. The answer updates the
// window, which stays complete, and settled work is not asked about again.
func TestRemoteHubSourceCompleteWindowRefreshesRunningWork(t *testing.T) {
	running, done := appwire.TurnStatusInProgress, appwire.TurnStatusCompleted
	// Entry 2 is live state the history never recorded under that position.
	remote := newObservedRemote(t,
		scriptedReply{result: observedTurnPage("", 7, running, 300, observedItem{1, 7, running}, observedItem{2, 0, running}, observedItem{3, 7, running}, observedItem{4, 7, done})},
		scriptedReply{result: observedTurnPage(remoteItemCursor(t, 3), 12, done, 900, observedItem{3, 9, done})},
		scriptedReply{result: observedTurnPage("", 12, done, 900, observedItem{1, 8, done})},
	)
	first := remote.list(t, "")
	cursor := inverseCursor(t, first.Identity, appwire.ThreadItemPosition{Entry: 4})

	// The host answered with fewer items than the window holds: only what it
	// confirmed is served, and the rest stays reachable.
	served := remote.list(t, cursor)
	requireObservedItems(t, served, observedItem{3, 9, done})
	requireObservedTurn(t, served, 12, done, 900)
	if served.Exhausted || served.Candidates.OlderCursor == "" {
		t.Fatalf("partly refreshed page = %+v, want a continuation", served)
	}
	var asked appwire.ThreadTurnsListParams
	if err := json.Unmarshal(lastMethodCall(t, remote.calls(), appwire.MethodThreadTurnsList), &asked); err != nil {
		t.Fatalf("decode refresh params: %v", err)
	}
	if asked.Cursor != "" || asked.Before == nil || *asked.Before != (appwire.ThreadItemPosition{Entry: 4}) {
		t.Fatalf("refresh asked cursor %q before %+v, want the caller's boundary alone", asked.Cursor, asked.Before)
	}

	served = remote.list(t, served.Candidates.OlderCursor)
	requireObservedItems(t, served, observedItem{1, 8, done})
	if !served.Exhausted {
		t.Fatalf("oldest page = %+v, want exhaustion", served)
	}

	requireObservedItems(t, remote.list(t, cursor), observedItem{1, 8, done}, observedItem{3, 9, done})
	if sent := wireCalls(remote.calls()); len(sent) != 3 {
		t.Fatalf("wire calls = %d, want the first page and two refreshes", len(sent))
	}
}

// Asking about running work never takes a retained page away: without a usable
// answer the retained copy is served, still under its own identity.
func TestRemoteHubSourceCompleteWindowServesRetainedCopyWithoutRefresh(t *testing.T) {
	running, done := appwire.TurnStatusInProgress, appwire.TurnStatusCompleted
	for _, test := range []struct {
		name     string
		detached bool
		reply    scriptedReply
	}{
		{name: "detached", detached: true},
		{name: "connection lost while asking", reply: scriptedReply{closeConn: true}},
		{name: "host refuses", reply: scriptedReply{wireErr: &appwire.WireError{Code: appwire.CodeInvalidParams}}},
		{name: "host names nothing older", reply: scriptedReply{result: appwire.ThreadTurnsListResponse{}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			remote := newObservedRemote(t,
				scriptedReply{result: observedTurnPage("", 7, running, 300, observedItem{1, 2, done}, observedItem{2, 7, running}, observedItem{3, 7, done})},
				test.reply,
			)
			first := remote.list(t, "")
			remote.attached = !test.detached

			served := remote.list(t, inverseCursor(t, first.Identity, appwire.ThreadItemPosition{Entry: 3}))
			requireObservedItems(t, served, observedItem{1, 2, done}, observedItem{2, 7, running})
			if served.Identity != first.Identity || !served.Exhausted {
				t.Fatalf("retained page = %+v, want the exhausted window under identity %+v", served, first.Identity)
			}
		})
	}
}

// A refresh that names another item at a retained position proves the
// transcript was rewritten under the cursor, so the continuation fails closed.
func TestRemoteHubSourceCompleteWindowRefreshContradictionIsStale(t *testing.T) {
	running := appwire.TurnStatusInProgress
	rewritten := observedTurnPage("", 9, running, 300, observedItem{1, 9, running})
	rewritten.Data[0].Items[0].TranscriptKey = "another-item"
	remote := newObservedRemote(t,
		scriptedReply{result: observedTurnPage("", 7, running, 300, observedItem{1, 7, running}, observedItem{2, 7, running})},
		scriptedReply{result: rewritten},
	)
	first := remote.list(t, "")
	_, err := remote.source.ListItemCandidates(t.Context(), appwire.ThreadTurnsListParams{
		Ref: "host:t1", ItemsView: "fragment", Cursor: inverseCursor(t, first.Identity, appwire.ThreadItemPosition{Entry: 2}),
	})
	requireInverseStale(t, err)
}
