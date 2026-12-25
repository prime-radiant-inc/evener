package appsource

import (
	"context"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appitempaging"
)

// A window that reached the oldest item answers continuations without the remote
// hub, so it must hold the newest observed version of each item and turn: a
// person scrolling back would otherwise see a finished call as still running.
func TestRemoteHubSourceCompleteWindowServesNewestObservedVersions(t *testing.T) {
	const settledOutput = "result"
	// One turn whose call at entry 2 runs until entry 4 records its result and
	// entry 6 ends the turn. The item at entry 1 never changes.
	whole := func(settled bool) appwire.ThreadReadResponse {
		turn := appwire.Turn{ID: "turn-1", Status: appwire.TurnStatusInProgress, Version: 3}
		call := appwire.ThreadItem{Type: "commandExecution", Status: appwire.TurnStatusInProgress, Version: 3}
		if settled {
			turn.Status, turn.Version = appwire.TurnStatusCompleted, 7
			call.Status, call.Version, call.Output = appwire.TurnStatusCompleted, 5, settledOutput
		}
		message := appwire.ThreadItem{Type: "text", Version: 2}
		last := appwire.ThreadItem{Type: "text", Version: 4}
		for entry, item := range []*appwire.ThreadItem{&message, &call, &last} {
			position := appwire.ThreadItemPosition{Entry: uint64(entry + 1)}
			item.ID, item.TranscriptKey, item.Position = "item-"+string(rune('1'+entry)), "key-"+string(rune('1'+entry)), &position
			turn.Items = append(turn.Items, *item)
		}
		return appwire.ThreadReadResponse{Thread: appwire.Thread{Turns: []appwire.Turn{turn}}}
	}

	for _, tc := range []struct {
		name  string
		reads []appwire.ThreadReadResponse
	}{
		{"outcome observed after the running call", []appwire.ThreadReadResponse{whole(false), whole(true)}},
		{"older observation arrives late", []appwire.ThreadReadResponse{whole(true), whole(false)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// No client function: the window alone answers.
			source := NewRemoteHubSource("host", nil, nil)
			var cursor string
			for index, read := range tc.reads {
				result, err := source.ItemCandidatesFromRead(context.Background(), appwire.ThreadReadParams{Ref: "host:t1"}, read)
				if err != nil {
					t.Fatalf("read %d: %v", index, err)
				}
				if index > 0 {
					continue
				}
				// The cursor another viewer holds from the first read.
				if cursor, err = appitempaging.EncodeCursor(result.Identity, appwire.ThreadItemPosition{Entry: 3}); err != nil {
					t.Fatalf("encode cursor: %v", err)
				}
			}
			page, err := source.ListItemCandidates(context.Background(), appwire.ThreadTurnsListParams{
				Ref: "host:t1", ItemsView: "fragment", Cursor: cursor,
			})
			if err != nil {
				t.Fatalf("continuation: %v", err)
			}
			if !sameItemEntries(page.Candidates.Candidates, 1, 2) {
				t.Fatalf("continuation entries = %v, want [1 2]", itemEntryPositions(page.Candidates.Candidates))
			}
			call := page.Candidates.Candidates[1].Item
			if call.Version != 5 || call.Status != appwire.TurnStatusCompleted || call.Output != settledOutput {
				t.Errorf("call = version %d status %q output %q, want the settled version 5", call.Version, call.Status, call.Output)
			}
			for _, candidate := range page.Candidates.Candidates {
				if candidate.Turn.Version != 7 || candidate.Turn.Status != appwire.TurnStatusCompleted {
					t.Errorf("turn on entry %d = version %d status %q, want the settled version 7", candidate.Position.Entry, candidate.Turn.Version, candidate.Turn.Status)
				}
			}
		})
	}
}
