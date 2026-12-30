package watch

import (
	"context"
	"testing"

	"primeradiant.com/evener/appwire"
)

func TestHubHistoryStreamWatermark(t *testing.T) {
	t.Parallel()
	var history HubHistory
	if _, err := history.Continuation("local:worker", "worker", "7@worker", "a", "b"); err == nil {
		t.Fatal("lookup before first stream cut succeeded")
	}
	read := &appwire.ThreadReadResponse{Epoch: 1, Snapshot: &appwire.SnapshotIdentity{Incarnation: "stream", Length: 9}}
	for _, update := range []*appwire.ThreadReadResponse{read, nil, {Epoch: 2}} {
		if err := history.Observe(update); err != nil {
			t.Fatal(err)
		}
	}
	read.Snapshot.Length--
	if err := history.Observe(read); err == nil {
		t.Fatal("accepted a regression in the same history")
	}
	read.Epoch++
	if err := history.Observe(read); err != nil {
		t.Fatal(err)
	}
	read.Snapshot.Incarnation = "rebuilt"
	read.Snapshot.Length--
	if err := history.Observe(read); err != nil {
		t.Fatal(err)
	}
}

func TestHubHistoryReasksOnlyThisLookup(t *testing.T) {
	t.Parallel()
	var history HubHistory
	stream := appwire.SnapshotIdentity{Incarnation: "stream", Length: 9}
	fresh := appwire.SnapshotIdentity{Incarnation: "stream", Length: 11}
	update := &appwire.ThreadReadResponse{Epoch: 1, Snapshot: &stream}
	if err := history.Observe(update); err != nil {
		t.Fatal(err)
	}
	lookup, err := history.Continuation("local:worker", "worker", "7@worker", "a", "b")
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	matches, retry, err := lookup.Read(t.Context(), func(ctx context.Context, r appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
		calls++
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("unbounded read")
		}
		if err := r.Validate(); err != nil {
			t.Fatal(err)
		}
		if calls == 2 {
			if r.Turns == nil || r.Turns.Ref != "local:worker" || r.Turns.ItemLimit != 1 {
				t.Fatalf("fresh request = %+v", r)
			}
			page := appwire.HistoryTurnsResponse(appwire.ThreadTurnsListResponse{Snapshot: &fresh, Epoch: 2})
			return appwire.SessionOperationResponse{Turns: &page}, nil
		}
		want := appwire.AnswerContinuationQuery{AncestorTurnID: "a", CandidateTurnID: "b"}
		if r.Read == nil || r.Read.Ref != "local:worker" || r.Read.AnswerContinuation == nil || *r.Read.AnswerContinuation != want || r.Read.HeldSnapshot == nil {
			t.Fatalf("verdict request = %+v", r.Read)
		}
		if calls == 1 && *r.Read.HeldSnapshot == stream {
			return appwire.SessionOperationResponse{}, appwire.TranscriptItemCursorStale()
		}
		if calls != 3 || *r.Read.HeldSnapshot != fresh {
			t.Fatalf("call %d held %+v", calls, r.Read.HeldSnapshot)
		}
		read := appwire.ThreadReadResponse{Snapshot: &fresh, Epoch: 2, BootGeneration: "7@worker"}
		read.Thread.Evener.Ref, read.Thread.Evener.InstanceID = "local:worker", "worker"
		read.AnswerContinuation = &appwire.AnswerContinuationVerdict{AncestorTurnID: "a", CandidateTurnID: "b"}
		response := appwire.HistoryReadResponse(read)
		return appwire.SessionOperationResponse{Read: &response}, nil
	})
	if matches || retry || err != nil || calls != 3 {
		t.Fatalf("negative verdict: matches=%v retry=%v err=%v calls=%d", matches, retry, err, calls)
	}
	update.Epoch = 2
	update.Snapshot = &appwire.SnapshotIdentity{Incarnation: "stream", Length: 10}
	if err := history.Observe(update); err != nil {
		t.Fatalf("queued stream cut after lookup: %v", err)
	}
}

func TestHubHistoryRejectsUnusableRepairEvidence(t *testing.T) {
	t.Parallel()
	var history HubHistory
	cut := &appwire.SnapshotIdentity{Incarnation: "stream", Length: 9}
	if err := history.Observe(&appwire.ThreadReadResponse{Snapshot: cut}); err != nil {
		t.Fatal(err)
	}
	replaced := appwire.HistoryTurnsResponse(appwire.ThreadTurnsListResponse{Snapshot: cut, BootGeneration: "8@worker"})
	for _, page := range []*appwire.ThreadHistoryTurnsListResponse{nil, {}, &replaced} {
		lookup, err := history.Continuation("local:worker", "worker", "7@worker", "a", "b")
		if err != nil {
			t.Fatal(err)
		}
		calls := 0
		matches, retry, err := lookup.Read(t.Context(), func(_ context.Context, r appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
			calls++
			if calls == 1 {
				return appwire.SessionOperationResponse{}, appwire.TranscriptItemCursorStale()
			}
			if calls != 2 || r.Turns == nil {
				t.Fatalf("unexpected call %d: %+v", calls, r)
			}
			return appwire.SessionOperationResponse{Turns: page}, nil
		})
		if matches || retry || err == nil || calls != 2 {
			t.Fatalf("page %+v: matches=%v retry=%v err=%v calls=%d", page, matches, retry, err, calls)
		}
	}
}
