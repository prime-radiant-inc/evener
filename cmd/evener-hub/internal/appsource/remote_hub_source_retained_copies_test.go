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
	replies  []scriptedReply
	attached bool
}

func newObservedRemote(t *testing.T, replies ...scriptedReply) *observedRemote {
	t.Helper()
	remote := &observedRemote{replies: replies, attached: true}
	next := 0
	client, _ := newScriptedClient(t, func(string, json.RawMessage) scriptedReply {
		if next >= len(remote.replies) {
			t.Errorf("unexpected remote request %d", next+1)
			return scriptedReply{wireErr: &appwire.WireError{Code: appwire.CodeInternalError}}
		}
		next++
		return remote.replies[next-1]
	})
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

// A remote that sends no versions leaves its copies unordered, so the copy
// observed last is served, for the turn as for its items.
func TestRemoteHubSourceRetainedWindowServesLastUnversionedCopies(t *testing.T) {
	running, done := appwire.TurnStatusInProgress, appwire.TurnStatusCompleted
	remote := newObservedRemote(t,
		scriptedReply{result: observedTurnPage("", 0, running, 300, observedItem{1, 0, done}, observedItem{2, 0, running}, observedItem{3, 0, done})},
		scriptedReply{result: observedTurnPage("", 0, done, 900, observedItem{1, 0, done}, observedItem{2, 0, done}, observedItem{3, 0, done})},
	)
	remote.list(t, "")
	last := remote.list(t, "")
	remote.attached = false

	served := remote.list(t, inverseCursor(t, last.Identity, appwire.ThreadItemPosition{Entry: 3}))
	requireObservedItems(t, served, observedItem{1, 0, done}, observedItem{2, 0, done})
	requireObservedTurn(t, served, 0, done, 900)
}
