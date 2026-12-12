package hub

// Sharing pins for the navigation capture's metas projection.
//
// Every capture projects one schema.SessionMeta (1736 bytes) per past row and
// per remote thread. That projection is a pure function of the past index's
// generation and the remote fetch's generation, so a capture whose pair is
// unchanged can read the previous capture's immutable slice instead of
// rebuilding tens of megabytes. Sharing has three obligations: an unchanged
// pair shares, either generation moving rebuilds, and the shared slice carries
// no spare capacity for a reader's append to write into.

import (
	"reflect"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// TestNavigationCaptureSharesMetasAcrossUnchangedCaptures pins the steady-state
// capture: the past index and the remote fetch have not moved, so the second
// capture reads the first capture's projection instead of allocating another.
func TestNavigationCaptureSharesMetasAcrossUnchangedCaptures(t *testing.T) {
	// Without sharing a capture pays two per-tick prices: the past index's row
	// listing (472 bytes per row) and the metas projection (1736 bytes per past
	// and remote row). The budgets sit above the per-capture bookkeeping a
	// shared projection still pays and far below a rebuild of either slice.
	tests := []struct {
		name   string
		past   int
		remote int
		budget int64
	}{
		{name: "past rows", past: 4000, budget: 1 << 20},
		// Remote rows add the remote metas values and the fetch's own
		// per-thread work, which the shared projection does not cover.
		{name: "past and remote rows", past: 4000, remote: 200, budget: 3 << 20},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			web, _ := captureWithRemoteRows(t, tt.past, tt.remote)
			first := web.navigationSnapshotInputs(t.Context())
			second := web.navigationSnapshotInputs(t.Context())
			if got, want := len(second.metas), tt.past+tt.remote; got != want {
				t.Fatalf("capture metas = %d rows, want %d", got, want)
			}

			measurement := testing.Benchmark(func(b *testing.B) {
				web.navigationSnapshotInputs(b.Context())
				b.ReportAllocs()
				for b.Loop() {
					web.navigationSnapshotInputs(b.Context())
				}
			})
			got := measurement.AllocedBytesPerOp()
			t.Logf("unchanged-generation capture of %d rows: %d bytes and %d allocs per capture, budget %d bytes",
				tt.past+tt.remote, got, measurement.AllocsPerOp(), tt.budget)
			if got > tt.budget {
				t.Fatalf("unchanged-generation capture allocated %d bytes for %d rows, budget %d: the capture rebuilt a slice the previous capture already projected",
					got, tt.past+tt.remote, tt.budget)
			}
			if &first.metas[0] != &second.metas[0] {
				t.Fatalf("an unchanged past index and remote fetch rebuilt %d metas instead of sharing the previous capture's projection", len(second.metas))
			}
		})
	}
}

// TestNavigationCaptureSharedMetasMatchAFreshProjection is the identity oracle
// for sharing: the slice a capture reads must equal one projected now from the
// installed rows and the remote fetch, in the same order.
func TestNavigationCaptureSharedMetasMatchAFreshProjection(t *testing.T) {
	web, _ := captureWithRemoteRows(t, 64, 3)
	web.navigationSnapshotInputs(t.Context())
	snapshot := web.navigationSnapshotInputs(t.Context())

	fresh := make([]schema.SessionMeta, 0, len(snapshot.metas))
	for _, entry := range web.cfg.Past.All() {
		row := entry.Row()
		meta := row.Meta()
		// The capture projects the row, so its prompt is the retained title
		// prefix: the full prompt is not resident.
		if meta.OriginalPrompt != row.PromptPrefix {
			t.Fatalf("capture meta prompt = %q, want the row's retained prefix", meta.OriginalPrompt)
		}
		fresh = append(fresh, meta)
	}
	for _, thread := range web.cfg.RemoteThreadCache.Snapshot().Threads {
		meta, _, ok := appThreadTreeEntries(thread)
		if !ok {
			continue
		}
		fresh = append(fresh, meta)
	}
	if !reflect.DeepEqual(snapshot.metas, fresh) {
		t.Fatalf("shared metas differ from a fresh projection of the installed rows and remote fetch: got %d rows, want %d",
			len(snapshot.metas), len(fresh))
	}
}

// TestNavigationCaptureMetasAppendStaysOutOfTheSharedProjection pins the shared
// slice's spare capacity: a reader that appends to a capture's metas must
// allocate, never write past the shared slice's length.
func TestNavigationCaptureMetasAppendStaysOutOfTheSharedProjection(t *testing.T) {
	web, _ := captureWithRemoteRows(t, 3, 0)
	// One thread projects and one cannot (no ref, no source), so the capture
	// builds a slice shorter than the capacity it sized for the fetch: the
	// shape that leaves a reader's append room to race another reader in the
	// shared array.
	web.cfg.RemoteThreadCache.Store(remoteThreadSnapshotForTest([]appwire.Thread{
		{ID: "th_1", Source: "host-a", Evener: appwire.EvenerThread{Ref: "host-a:th_1"}},
		{},
	}, true), nil)
	first := web.navigationSnapshotInputs(t.Context())
	if got, want := len(first.metas), 4; got != want {
		t.Fatalf("capture metas = %d rows, want %d (past rows plus the one projectable remote row)", got, want)
	}
	if got, want := cap(first.metas), len(first.metas); got != want {
		t.Fatalf("capture metas capacity = %d for %d rows: an append can write past the shared projection's length", got, want)
	}
	_ = append(first.metas, schema.SessionMeta{ID: "appended-row"})
	second := web.navigationSnapshotInputs(t.Context())
	for _, meta := range second.metas {
		if meta.ID == "appended-row" {
			t.Fatal("an append to one capture's metas reached the projection the next capture reads")
		}
	}
}

// TestNavigationCaptureRebuildsSharedMetasWhenGenerationsMove pins both halves
// of the sharing key: a past-index install and a remote-fetch publish each make
// the next capture project again.
func TestNavigationCaptureRebuildsSharedMetasWhenGenerationsMove(t *testing.T) {
	t.Run("past index", func(t *testing.T) {
		web, _ := captureWithRemoteRows(t, 3, 0)
		web.navigationSnapshotInputs(t.Context())
		web.cfg.Past.SeedForTest([]schema.SessionMeta{
			{ID: "replacement-a"},
			{ID: "replacement-b"},
			{ID: "replacement-c"},
		})
		after := web.navigationSnapshotInputs(t.Context())
		if got, want := sortedMetaIDs(after.metas), []string{"replacement-a", "replacement-b", "replacement-c"}; !slices.Equal(got, want) {
			t.Fatalf("capture metas after a past-index install = %v, want %v: the shared projection outlived its generation", got, want)
		}
	})
	t.Run("remote fetch", func(t *testing.T) {
		web, _ := captureWithRemoteRows(t, 2, 1)
		web.navigationSnapshotInputs(t.Context())
		threads := []appwire.Thread{{
			ID:     "th_replacement",
			Source: "host-a",
			Evener: appwire.EvenerThread{Ref: "host-a:th_replacement"},
		}}
		web.cfg.RemoteThreadCache.Store(remoteThreadSnapshotForTest(threads, true), nil)
		after := web.navigationSnapshotInputs(t.Context())
		ids := sortedMetaIDs(after.metas)
		if !slices.Contains(ids, "host-a:th_replacement") {
			t.Fatalf("capture metas after a remote publish = %v, want the published remote row", ids)
		}
		if slices.Contains(ids, "host-a:th_0") {
			t.Fatalf("capture metas after a remote publish = %v, still holds the replaced remote row", ids)
		}
	})
}

// sortedMetaIDs returns the metas' IDs in sorted order, so a fixture whose rows
// share a timestamp compares independently of the hub session ordering.
func sortedMetaIDs(metas []schema.SessionMeta) []string {
	ids := make([]string, 0, len(metas))
	for _, meta := range metas {
		ids = append(ids, meta.ID)
	}
	slices.Sort(ids)
	return ids
}
